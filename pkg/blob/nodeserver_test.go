/*
Copyright 2020 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package blob

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/mock_azclient"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/storage/armstorage/v2"
	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"

	"k8s.io/klog/v2"
	mount "k8s.io/mount-utils"
	utilexec "k8s.io/utils/exec"
	testingexec "k8s.io/utils/exec/testing"
	mount_azure_blob "sigs.k8s.io/blob-csi-driver/pkg/blobfuse-proxy/pb"
)

const (
	sourceTest = "./source_test"
	targetTest = "./target_test"
)

func TestInlineVolumeKeyVaultAccessDenied(t *testing.T) {
	volumeCap := &csi.VolumeCapability{
		AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
	}
	for _, field := range []string{"keyVaultURL", "KEYVAULTSECRETNAME", "keyVaultSecretVersion"} {
		for _, auth := range []struct {
			name        string
			clientID    string
			mountWithWI string
			tokens      string
		}{
			{name: "default"},
			{name: "clientID-without-token", clientID: "test-client"},
			{name: "clientID-with-token", clientID: "test-client", tokens: "test-token"},
			{name: "workload-identity-token", mountWithWI: trueValue, tokens: "test-token"},
		} {
			for _, operation := range []string{"NodePublishVolume", "NodeStageVolume"} {
				t.Run(field+"/"+auth.name+"/"+operation, func(t *testing.T) {
					d := NewFakeDriver()
					// Rejection must not need either credentials or a mounter.
					d.cloud = nil
					d.mounter = nil
					target := filepath.Join(t.TempDir(), "mount")
					attrib := map[string]string{
						ephemeralField:        trueValue,
						podNamespaceField:     "default",
						containerNameField:    "test-container",
						clientIDField:         auth.clientID,
						mountWithWITokenField: auth.mountWithWI,
						field:                 "test-value",
					}
					secrets := map[string]string{serviceAccountTokenField: auth.tokens}
					var err error
					if operation == "NodePublishVolume" {
						_, err = d.NodePublishVolume(context.Background(), &csi.NodePublishVolumeRequest{
							VolumeId: "inline-test", TargetPath: target,
							VolumeCapability: volumeCap, VolumeContext: attrib, Secrets: secrets,
						})
					} else {
						_, err = d.NodeStageVolume(context.Background(), &csi.NodeStageVolumeRequest{
							VolumeId: "inline-test", StagingTargetPath: target,
							VolumeCapability: volumeCap, VolumeContext: attrib, Secrets: secrets,
						})
					}
					assert.Equal(t, codes.InvalidArgument, status.Code(err))
					assert.EqualError(t, err, fmt.Sprintf(
						"rpc error: code = InvalidArgument desc = %s: %s is not allowed on inline volumes when allowInlineVolumeKeyAccessWithIdentity is false",
						operation, strings.ToLower(field)))
					_, statErr := os.Stat(target)
					assert.True(t, os.IsNotExist(statErr), "rejection must precede mount-point creation")
				})
			}
		}
	}
}

func TestNodeGetInfo(t *testing.T) {
	d := NewFakeDriver()

	// Test valid request
	req := csi.NodeGetInfoRequest{}
	resp, err := d.NodeGetInfo(context.Background(), &req)
	assert.NoError(t, err)
	assert.Equal(t, resp.GetNodeId(), fakeNodeID)
}

func TestNodeGetCapabilities(t *testing.T) {
	d := NewFakeDriver()
	capType := &csi.NodeServiceCapability_Rpc{
		Rpc: &csi.NodeServiceCapability_RPC{
			Type: csi.NodeServiceCapability_RPC_STAGE_UNSTAGE_VOLUME,
		},
	}
	capList := []*csi.NodeServiceCapability{{
		Type: capType,
	}}
	d.NSCap = capList
	// Test valid request
	req := csi.NodeGetCapabilitiesRequest{}
	resp, err := d.NodeGetCapabilities(context.Background(), &req)
	assert.NotNil(t, resp)
	assert.Equal(t, resp.Capabilities[0].GetType(), capType)
	assert.NoError(t, err)
}

func TestEnsureMountPoint(t *testing.T) {
	errorTarget := "./error_is_likely_target"
	alreadyExistTarget := "./false_is_likely_exist_target"
	falseTarget := "./false_is_likely_target"
	azureFile := "./azure.go"

	tests := []struct {
		desc        string
		target      string
		expectedErr error
	}{
		{
			desc:        "[Error] Mocked by IsLikelyNotMountPoint",
			target:      errorTarget,
			expectedErr: fmt.Errorf("fake IsLikelyNotMountPoint: fake error"),
		},
		{
			desc:        "[Error] Error opening file",
			target:      falseTarget,
			expectedErr: syscall.ENOENT,
		},
		{
			desc:        "[Error] Not a directory",
			target:      azureFile,
			expectedErr: &os.PathError{Op: "mkdir", Path: "./azure.go", Err: syscall.ENOTDIR},
		},
		{
			desc:        "[Success] Successful run",
			target:      targetTest,
			expectedErr: nil,
		},
		{
			desc:        "[Success] Already existing mount",
			target:      alreadyExistTarget,
			expectedErr: nil,
		},
	}

	// Setup
	_ = makeDir(alreadyExistTarget)
	d := NewFakeDriver()
	fakeMounter := &fakeMounter{}
	fakeExec := &testingexec.FakeExec{ExactOrder: true}
	d.mounter = &mount.SafeFormatAndMount{
		Interface: fakeMounter,
		Exec:      fakeExec,
	}

	for _, test := range tests {
		_, err := d.ensureMountPoint(test.target, 0777, true, false)
		if !reflect.DeepEqual(err, test.expectedErr) {
			t.Errorf("[%s]: Unexpected Error: %v, expected error: %v", test.desc, err, test.expectedErr)
		}
	}

	// Test shouldUnmount=false: mount table entry is authoritative, health probe
	// is skipped to avoid a data-plane ListBlobs on every NodePublishVolume
	// republish. Expect no error and no Unmount calls.
	unmountCountBefore := fakeMounter.unmountCount
	_, err := d.ensureMountPoint(falseTarget, 0777, false, false)
	if err != nil {
		t.Errorf("[shouldUnmount=false] expected no error when mount table entry is present, got %v", err)
	}
	if fakeMounter.unmountCount != unmountCountBefore {
		t.Errorf("[shouldUnmount=false] expected no Unmount calls, but got %d", fakeMounter.unmountCount-unmountCountBefore)
	}

	// Clean up
	err = os.RemoveAll(alreadyExistTarget)
	assert.NoError(t, err)
	err = os.RemoveAll(targetTest)
	assert.NoError(t, err)
}

func TestEnsureMountPointEphemeralLogVerbosity(t *testing.T) {
	// The "already mounted to target ..." log is demoted to V(6) for the
	// ephemeral (CSI inline) volume path to avoid flooding logs on kubelet
	// republish reconciles. Non-ephemeral callers must keep V(2) visibility.
	alreadyMountedTarget := "./false_is_likely_ephemeral_target"
	_ = makeDir(alreadyMountedTarget)
	defer func() { _ = os.RemoveAll(alreadyMountedTarget) }()

	d := NewFakeDriver()
	fakeMounter := &fakeMounter{}
	fakeExec := &testingexec.FakeExec{ExactOrder: true}
	d.mounter = &mount.SafeFormatAndMount{
		Interface: fakeMounter,
		Exec:      fakeExec,
	}

	buf := new(bytes.Buffer)
	// klog defaults to logtostderr=true, which bypasses SetOutput. Disable it
	// so the buffer captures the log output.
	klog.LogToStderr(false)
	defer klog.LogToStderr(true)
	klog.SetOutput(buf)
	defer klog.SetOutput(io.Discard)
	var vLevel klog.Level
	defer func() { _ = vLevel.Set("0") }()

	tests := []struct {
		name         string
		v            string
		ephemeralVol bool
		expectLog    bool
	}{
		{
			name:         "non-ephemeral: already-mounted log is visible at V(2)",
			v:            "2",
			ephemeralVol: false,
			expectLog:    true,
		},
		{
			name:         "ephemeral: already-mounted log is suppressed at V(2)",
			v:            "2",
			ephemeralVol: true,
			expectLog:    false,
		},
		{
			name:         "ephemeral: already-mounted log is visible at V(6)",
			v:            "6",
			ephemeralVol: true,
			expectLog:    true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_ = vLevel.Set(test.v)
			buf.Reset()

			// shouldUnmount=false hits the fast "already mounted" branch
			// (mount table entry authoritative, no probe).
			_, err := d.ensureMountPoint(alreadyMountedTarget, 0777, false, test.ephemeralVol)
			assert.NoError(t, err)
			klog.Flush()

			if test.expectLog {
				assert.Contains(t, buf.String(), "already mounted to target")
			} else {
				assert.NotContains(t, buf.String(), "already mounted to target")
			}
		})
	}
}

func TestNewMountClient(t *testing.T) {
	conn, _ := grpc.DialContext(context.TODO(), "unix://tmp/proxy.sock", grpc.WithInsecure())
	// No need to check for error because the socket is not available and
	// will result in following error: failed to build resolver: invalid (non-empty) authority: tmp
	client := NewMountClient(conn)
	valueType := reflect.TypeOf(client).String()
	assert.Equal(t, valueType, "*blob.MountClient")
}

func TestNodePublishVolume(t *testing.T) {
	volumeCap := csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER}
	createDirError := status.Errorf(codes.Internal,
		"Could not mount target \"./azure.go\": mkdir ./azure.go: not a directory")
	if runtime.GOOS == "windows" {
		createDirError = status.Errorf(codes.Internal,
			"Could not mount target \"./azure.go\": mkdir ./azure.go: "+
				"The system cannot find the path specified.")
	}
	tests := []struct {
		desc        string
		setup       func(*Driver)
		req         *csi.NodePublishVolumeRequest
		expectedErr error
		cleanup     func(*Driver)
		postCheck   func(*testing.T, *csi.NodePublishVolumeRequest)
	}{
		{
			desc:        "Volume capabilities missing",
			req:         &csi.NodePublishVolumeRequest{},
			expectedErr: status.Error(codes.InvalidArgument, "Volume capability missing in request"),
		},
		{
			desc:        "Volume ID missing",
			req:         &csi.NodePublishVolumeRequest{VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap}},
			expectedErr: status.Error(codes.InvalidArgument, "Volume ID missing in request"),
		},
		{
			desc: "Stage path missing",
			req: &csi.NodePublishVolumeRequest{VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:   "vol_1",
				TargetPath: sourceTest},
			expectedErr: status.Error(codes.InvalidArgument, "Staging target not provided"),
		},
		{
			desc: "Stage target path missing",
			req: &csi.NodePublishVolumeRequest{VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:          "vol_1",
				StagingTargetPath: sourceTest},
			expectedErr: status.Error(codes.InvalidArgument, "Target path not provided"),
		},
		{
			desc: "Valid request read only",
			req: &csi.NodePublishVolumeRequest{
				VolumeCapability:  &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:          "vol_1",
				TargetPath:        targetTest,
				StagingTargetPath: sourceTest,
				VolumeContext: map[string]string{
					mountPermissionsField:   "0755",
					storageAccountNameField: "persistent-account",
				},
				Readonly: true,
			},
			expectedErr: nil,
			postCheck: func(t *testing.T, req *csi.NodePublishVolumeRequest) {
				if value := getValueInMap(req.VolumeContext, storageAccountNameField); value != "persistent-account" {
					t.Errorf("expected persistent volume storageAccountName to be preserved, got %q", value)
				}
			},
		},
		{
			desc: "Error creating directory",
			req: &csi.NodePublishVolumeRequest{VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:          "vol_1",
				TargetPath:        "./azure.go",
				StagingTargetPath: sourceTest,
				Readonly:          true},
			expectedErr: createDirError,
		},
		{
			desc: "Error mounting resource busy",
			req: &csi.NodePublishVolumeRequest{VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:          "vol_1",
				TargetPath:        targetTest,
				StagingTargetPath: sourceTest,
				Readonly:          true},
			expectedErr: nil,
		},
		{
			desc: "[Error] invalid mountPermissions",
			req: &csi.NodePublishVolumeRequest{
				VolumeCapability:  &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:          "vol_1",
				TargetPath:        targetTest,
				StagingTargetPath: sourceTest,
				VolumeContext: map[string]string{
					mountPermissionsField: "07ab",
				},
			},
			expectedErr: status.Error(codes.InvalidArgument, fmt.Sprintf("invalid mountPermissions %s", "07ab")),
		},
		{
			desc: "Valid request with service account token and clientID",
			setup: func(d *Driver) {
				// Mock NodeStageVolume to return success
				d.cloud.ResourceGroup = "rg"
				d.enableBlobMockMount = true
				// Create the directory for token file
				defaultAzureOAuthTokenDir = "./blob.csi.azure.com/"
				_ = makeDir(defaultAzureOAuthTokenDir)
			},
			cleanup: func(_ *Driver) {
				_ = os.RemoveAll(defaultAzureOAuthTokenDir)
			},
			req: &csi.NodePublishVolumeRequest{
				VolumeCapability:  &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:          "vol_1",
				TargetPath:        targetTest,
				StagingTargetPath: sourceTest,
				VolumeContext: map[string]string{
					serviceAccountTokenField: `{"api://AzureADTokenExchange":{"token":"test-token","expirationTimestamp":"2023-01-01T00:00:00Z"}}`,
					mountWithWITokenField:    "true",
					clientIDField:            "client-id-value",
					storageAccountNameField:  "test-account",
				},
			},
			expectedErr: nil,
		},
		{
			desc: "Valid request with service account token from secrets and clientID",
			setup: func(d *Driver) {
				d.cloud.ResourceGroup = "rg"
				d.enableBlobMockMount = true
				defaultAzureOAuthTokenDir = "./blob.csi.azure.com/"
				_ = makeDir(defaultAzureOAuthTokenDir)
			},
			cleanup: func(_ *Driver) {
				_ = os.RemoveAll(defaultAzureOAuthTokenDir)
			},
			req: &csi.NodePublishVolumeRequest{
				VolumeCapability:  &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:          "vol_1",
				TargetPath:        targetTest,
				StagingTargetPath: sourceTest,
				VolumeContext: map[string]string{
					mountWithWITokenField:   "true",
					clientIDField:           "client-id-value",
					storageAccountNameField: "test-account",
				},
				Secrets: map[string]string{
					serviceAccountTokenField: `{"api://AzureADTokenExchange":{"token":"test-token","expirationTimestamp":"2023-01-01T00:00:00Z"}}`,
				},
			},
			expectedErr: nil,
		},
		{
			desc: "Valid request with ephemeral volume",
			setup: func(d *Driver) {
				// Mock NodeStageVolume to return success
				d.cloud.ResourceGroup = "rg"
				d.enableBlobMockMount = true
				d.allowInlineVolumeKeyAccessWithIdentity = true
			},
			req: &csi.NodePublishVolumeRequest{
				VolumeCapability:  &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:          "vol_1",
				TargetPath:        targetTest,
				StagingTargetPath: sourceTest,
				VolumeContext: map[string]string{
					"csi.storage.k8s.io/ephemeral":     "true",
					"csi.storage.k8s.io/pod.namespace": "test-namespace",
					"containername":                    "test-container", // Add container name to avoid error
					storageAccountField:                "teststorageaccount",
					storageAccountNameField:            "teststorageaccount",
					storageAuthTypeField:               storageAuthTypeMSI,
				},
			},
			expectedErr: nil,
			postCheck: func(t *testing.T, req *csi.NodePublishVolumeRequest) {
				if value := getValueInMap(req.VolumeContext, storageAccountNameField); value != "teststorageaccount" {
					t.Errorf("expected explicitly allowed storageAccountName to be preserved, got %q", value)
				}
			},
			cleanup: func(d *Driver) {
				d.allowInlineVolumeKeyAccessWithIdentity = false
			},
		},
		{
			desc: "Ephemeral volume clears both storage account fields when inline identity key access is disabled",
			setup: func(d *Driver) {
				d.cloud.ResourceGroup = "rg"
				d.enableBlobMockMount = true
			},
			req: &csi.NodePublishVolumeRequest{
				VolumeCapability:  &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:          "vol_1",
				TargetPath:        targetTest,
				StagingTargetPath: sourceTest,
				VolumeContext: map[string]string{
					ephemeralField:          trueValue,
					podNamespaceField:       "test-namespace",
					containerNameField:      "test-container",
					storageAccountField:     "canonical-account",
					storageAccountNameField: "compatibility-account",
				},
			},
			// With both account fields cleared and no Secret, the inline
			// server cannot be validated, so the mount fails closed.
			expectedErr: status.Error(codes.InvalidArgument,
				`NodeStageVolume: cannot validate server ".blob.core.windows.net" without a storage account and endpoint suffix`),
			postCheck: func(t *testing.T, req *csi.NodePublishVolumeRequest) {
				if value := getValueInMap(req.VolumeContext, storageAccountField); value != "" {
					t.Errorf("expected storageAccount to be cleared, got %q", value)
				}
				if value := getValueInMap(req.VolumeContext, storageAccountNameField); value != "" {
					t.Errorf("expected storageAccountName to be cleared, got %q", value)
				}
				if value := getValueInMap(req.VolumeContext, getAccountKeyFromSecretField); value != trueValue {
					t.Errorf("expected getAccountKeyFromSecret to be true, got %q", value)
				}
			},
		},
		{
			desc: "Ephemeral volume rejects Unicode attribute keys before applying the inline guard",
			req: &csi.NodePublishVolumeRequest{
				VolumeCapability:  &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:          "vol_1",
				TargetPath:        targetTest,
				StagingTargetPath: sourceTest,
				VolumeContext: map[string]string{
					ephemeralField:               trueValue,
					podNamespaceField:            "test-namespace",
					containerNameField:           "test-container",
					storageAccountField:          "victim-account",
					"ſtorageAccount":             "decoy",
					getAccountKeyFromSecretField: falseValue,
				},
			},
			expectedErr: status.Error(codes.InvalidArgument,
				`NodePublishVolume: invalid volume attribute key "ſtorageAccount": only ASCII characters are allowed`),
		},
		{
			desc: "Valid request with ephemeral volume and workload identity (clientID) should preserve storageAccount",
			setup: func(d *Driver) {
				d.cloud.ResourceGroup = "rg"
				d.enableBlobMockMount = true
			},
			req: &csi.NodePublishVolumeRequest{
				VolumeCapability:  &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:          "vol_1",
				TargetPath:        targetTest,
				StagingTargetPath: sourceTest,
				VolumeContext: map[string]string{
					"csi.storage.k8s.io/ephemeral":     "true",
					"csi.storage.k8s.io/pod.namespace": "test-namespace",
					containerNameField:                 "test-container",
					storageAccountField:                "teststorageaccount",
					storageAccountNameField:            "teststorageaccount",
					clientIDField:                      "test-client-id",
				},
			},
			expectedErr: nil,
			postCheck: func(t *testing.T, req *csi.NodePublishVolumeRequest) {
				if sa := req.VolumeContext[storageAccountField]; sa != "teststorageaccount" {
					t.Errorf("expected storageaccount to be preserved as 'teststorageaccount', got '%s'", sa)
				}
				if sa := getValueInMap(req.VolumeContext, storageAccountNameField); sa != "teststorageaccount" {
					t.Errorf("expected storageAccountName to be preserved as 'teststorageaccount', got '%s'", sa)
				}
				if v := req.VolumeContext[getAccountKeyFromSecretField]; v == trueValue {
					t.Errorf("expected getaccountkeyfromsecret to NOT be forced for WI ephemeral volume, but got 'true'")
				}
			},
		},
		{
			desc: "Valid request with ephemeral volume and mountWithWorkloadIdentityToken should preserve storageAccount",
			setup: func(d *Driver) {
				d.cloud.ResourceGroup = "rg"
				d.enableBlobMockMount = true
			},
			req: &csi.NodePublishVolumeRequest{
				VolumeCapability:  &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:          "vol_1",
				TargetPath:        targetTest,
				StagingTargetPath: sourceTest,
				VolumeContext: map[string]string{
					"csi.storage.k8s.io/ephemeral":     "true",
					"csi.storage.k8s.io/pod.namespace": "test-namespace",
					containerNameField:                 "test-container",
					storageAccountField:                "teststorageaccount",
					storageAccountNameField:            "teststorageaccount",
					clientIDField:                      "test-client-id",
					mountWithWITokenField:              trueValue,
				},
			},
			expectedErr: nil,
			postCheck: func(t *testing.T, req *csi.NodePublishVolumeRequest) {
				if sa := req.VolumeContext[storageAccountField]; sa != "teststorageaccount" {
					t.Errorf("expected storageaccount to be preserved as 'teststorageaccount', got '%s'", sa)
				}
				if sa := getValueInMap(req.VolumeContext, storageAccountNameField); sa != "teststorageaccount" {
					t.Errorf("expected storageAccountName to be preserved as 'teststorageaccount', got '%s'", sa)
				}
				if v := req.VolumeContext[getAccountKeyFromSecretField]; v == trueValue {
					t.Errorf("expected getaccountkeyfromsecret to NOT be forced for WI ephemeral volume, but got 'true'")
				}
			},
		},
		{
			desc: "[Success] Republish for clientID-only mount already mounted skips NodeStageVolume",
			setup: func(_ *Driver) {
				_ = makeDir("./false_is_likely_republish_clientid")
			},
			req: &csi.NodePublishVolumeRequest{
				VolumeCapability:  &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:          "csi-clientid-republish-already-mounted",
				TargetPath:        "./false_is_likely_republish_clientid",
				StagingTargetPath: sourceTest,
				Readonly:          true,
				VolumeContext: map[string]string{
					storageAccountField:      "teststorageaccount",
					containerNameField:       "testcontainer",
					clientIDField:            "test-client-id-1234",
					serviceAccountTokenField: `{"api://AzureADTokenExchange":{"token":"test-token","expirationTimestamp":"2023-01-01T00:00:00Z"}}`,
				},
			},
			expectedErr: nil,
			cleanup: func(_ *Driver) {
				_ = os.RemoveAll("./false_is_likely_republish_clientid")
			},
		},
		{
			desc: "[Success] Republish for ephemeral clientID-based mount already mounted skips NodeStageVolume",
			setup: func(_ *Driver) {
				_ = makeDir("./false_is_likely_republish_ephemeral")
			},
			req: &csi.NodePublishVolumeRequest{
				VolumeCapability:  &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:          "csi-ephemeral-clientid-republish-already-mounted",
				TargetPath:        "./false_is_likely_republish_ephemeral",
				StagingTargetPath: sourceTest,
				Readonly:          true,
				VolumeContext: map[string]string{
					ephemeralField:      "true",
					storageAccountField: "teststorageaccount",
					containerNameField:  "testcontainer",
					clientIDField:       "test-client-id-1234",
				},
			},
			expectedErr: nil,
			cleanup: func(_ *Driver) {
				_ = os.RemoveAll("./false_is_likely_republish_ephemeral")
			},
		},
		{
			desc: "Volume already mounted",
			setup: func(_ *Driver) {
				// Create the directory and ensure it's seen as already mounted
				_ = makeDir("./false_is_likely")
			},
			req: &csi.NodePublishVolumeRequest{
				VolumeCapability:  &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:          "vol_1",
				TargetPath:        "./false_is_likely", // This path will make IsLikelyNotMountPoint return false
				StagingTargetPath: sourceTest,
			},
			expectedErr: nil,
			cleanup: func(_ *Driver) {
				// Clean up the directory
				_ = os.RemoveAll("./false_is_likely")
			},
		},
		{
			desc: "enableBlobMockMount enabled",
			setup: func(d *Driver) {
				// Enable mock mount
				d.enableBlobMockMount = true

				// Create a temporary directory for the test
				_ = makeDir("./mock_mount_test")
			},
			req: &csi.NodePublishVolumeRequest{
				VolumeCapability:  &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:          "vol_1",
				TargetPath:        "./mock_mount_test",
				StagingTargetPath: sourceTest,
				VolumeContext: map[string]string{
					mountPermissionsField: "0755",
				},
			},
			expectedErr: nil,
			cleanup: func(d *Driver) {
				// Disable mock mount
				d.enableBlobMockMount = false

				// Clean up the directory
				_ = os.RemoveAll("./mock_mount_test")
			},
		},
		{
			desc: "enableBlobMockMount enabled - MakeDir fails",
			setup: func(d *Driver) {
				// Enable mock mount
				d.enableBlobMockMount = true
			},
			req: &csi.NodePublishVolumeRequest{
				VolumeCapability:  &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:          "vol_1",
				TargetPath:        "./azure.go", // This will fail because it's a file, not a directory
				StagingTargetPath: sourceTest,
				VolumeContext: map[string]string{
					mountPermissionsField: "0755",
				},
			},
			expectedErr: func() error {
				if runtime.GOOS == "windows" {
					t.Skip("Skipping test on ", runtime.GOOS)
					return nil
				}
				return status.Errorf(codes.Internal, "Could not mount target \"./azure.go\": mkdir ./azure.go: not a directory")
			}(),
		},
	}

	// Setup
	_ = makeDir(sourceTest)
	_ = makeDir(targetTest)
	d := NewFakeDriver()
	//d.cloud = provider.GetTestCloud(gomock.NewController(t))
	fakeMounter := &fakeMounter{}
	fakeExec := &testingexec.FakeExec{ExactOrder: true}
	d.mounter = &mount.SafeFormatAndMount{
		Interface: fakeMounter,
		Exec:      fakeExec,
	}

	for _, test := range tests {
		d.cloud.ResourceGroup = "rg"
		if test.setup != nil {
			test.setup(d)
		}
		_, err := d.NodePublishVolume(context.Background(), test.req)

		if !reflect.DeepEqual(err, test.expectedErr) {
			t.Errorf("Desc: %s - Unexpected error: %v - Expected: %v", test.desc, err, test.expectedErr)
		}
		if test.postCheck != nil {
			test.postCheck(t, test.req)
		}
		if test.cleanup != nil {
			test.cleanup(d)
		}
	}

	// Clean up
	_ = d.mounter.Unmount(sourceTest)
	err := d.mounter.Unmount(targetTest)
	assert.NoError(t, err)
	err = os.RemoveAll(sourceTest)
	assert.NoError(t, err)
	err = os.RemoveAll(targetTest)
	assert.NoError(t, err)
}

func TestNodePublishVolumeMountError(t *testing.T) {
	d := NewFakeDriver()
	fakeMounter := &fakeMounter{}
	fakeExec := &testingexec.FakeExec{ExactOrder: true}
	d.mounter = &mount.SafeFormatAndMount{
		Interface: fakeMounter,
		Exec:      fakeExec,
	}

	volumeCap := csi.VolumeCapability_AccessMode{
		Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
	}

	// Test case 1: Mount fails with source error
	targetPath := "./mount_test_target"
	_ = makeDir(targetPath)

	req := &csi.NodePublishVolumeRequest{
		VolumeId:          "vol_1",
		TargetPath:        targetPath,
		StagingTargetPath: "error_mount", // This will trigger an error in Mount
		VolumeCapability: &csi.VolumeCapability{
			AccessMode: &volumeCap,
		},
	}

	// Run the test
	_, err := d.NodePublishVolume(context.Background(), req)
	expectedErr := status.Errorf(codes.Internal, "Could not mount \"error_mount\" at \"./mount_test_target\": fake Mount: source error")
	if err == nil || err.Error() != expectedErr.Error() {
		t.Errorf("Expected error: %v, got: %v", expectedErr, err)
	}

	// Clean up
	_ = os.RemoveAll(targetPath)

	// Let's try a different approach
	// Let's create a custom fakeMounter that returns a specific error for Mount

	// We'll continue to use the same fakeMounter
	// It's already configured to return an error for paths containing "error_mount"

	// Create a test directory that doesn't exist
	nonExistentPath := "/tmp/non-existent-path-" + uuid.NewString()

	req = &csi.NodePublishVolumeRequest{
		VolumeId:          "vol_1",
		TargetPath:        nonExistentPath,
		StagingTargetPath: "error_mount", // This will trigger an error in Mount
		VolumeCapability: &csi.VolumeCapability{
			AccessMode: &volumeCap,
		},
	}

	// Run the test
	_, err = d.NodePublishVolume(context.Background(), req)

	// The error should be about failing to mount, not about removing the target
	// because the target doesn't exist
	expectedErr = status.Errorf(codes.Internal, "Could not mount \"error_mount\" at \"%s\": fake Mount: source error", nonExistentPath)
	if err == nil || err.Error() != expectedErr.Error() {
		t.Errorf("Expected error: %v, got: %v", expectedErr, err)
	}
}

func TestNodePublishVolumeIdempotentMount(t *testing.T) {
	if runtime.GOOS != "linux" || os.Getuid() != 0 {
		return
	}
	_ = makeDir(sourceTest)
	_ = makeDir(targetTest)
	d := NewFakeDriver()
	d.mounter = &mount.SafeFormatAndMount{
		Interface: mount.New(""),
		Exec:      utilexec.New(),
	}

	volumeCap := csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER}
	req := csi.NodePublishVolumeRequest{VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
		VolumeId:          "vol_1",
		TargetPath:        targetTest,
		StagingTargetPath: sourceTest,
		Readonly:          true}

	_, err := d.NodePublishVolume(context.Background(), &req)
	assert.NoError(t, err)
	_, err = d.NodePublishVolume(context.Background(), &req)
	assert.NoError(t, err)

	// ensure the target not be mounted twice
	targetAbs, err := filepath.Abs(targetTest)
	assert.NoError(t, err)

	mountList, err := d.mounter.List()
	assert.NoError(t, err)
	mountPointNum := 0
	for _, mountPoint := range mountList {
		if mountPoint.Path == targetAbs {
			mountPointNum++
		}
	}
	assert.Equal(t, 1, mountPointNum)
	err = d.mounter.Unmount(targetTest)
	assert.NoError(t, err)
	_ = d.mounter.Unmount(targetTest)
	err = os.RemoveAll(sourceTest)
	assert.NoError(t, err)
	err = os.RemoveAll(targetTest)
	assert.NoError(t, err)
}

func TestNodeUnpublishVolume(t *testing.T) {
	tests := []struct {
		desc        string
		setup       func(*Driver)
		req         *csi.NodeUnpublishVolumeRequest
		expectedErr error
		cleanup     func(*Driver)
	}{
		{
			desc:        "Volume ID missing",
			req:         &csi.NodeUnpublishVolumeRequest{TargetPath: targetTest},
			expectedErr: status.Error(codes.InvalidArgument, "Volume ID missing in request"),
		},
		{
			desc:        "Target missing",
			req:         &csi.NodeUnpublishVolumeRequest{VolumeId: "vol_1"},
			expectedErr: status.Error(codes.InvalidArgument, "Target path missing in request"),
		},
		{
			desc:        "Valid request",
			req:         &csi.NodeUnpublishVolumeRequest{TargetPath: "./abc.go", VolumeId: "vol_1"},
			expectedErr: nil,
		},
	}

	// Setup
	_ = makeDir(sourceTest)
	_ = makeDir(targetTest)
	d := NewFakeDriver()

	fakeMounter := &fakeMounter{}
	fakeExec := &testingexec.FakeExec{ExactOrder: true}
	d.mounter = &mount.SafeFormatAndMount{
		Interface: fakeMounter,
		Exec:      fakeExec,
	}

	for _, test := range tests {
		if test.setup != nil {
			test.setup(d)
		}
		_, err := d.NodeUnpublishVolume(context.Background(), test.req)

		if !reflect.DeepEqual(err, test.expectedErr) {
			t.Errorf("Unexpected error: %v", err)
		}
		if test.cleanup != nil {
			test.cleanup(d)
		}
	}

	//Clean up
	err := d.mounter.Unmount(targetTest)
	assert.NoError(t, err)
	err = os.RemoveAll(sourceTest)
	assert.NoError(t, err)
	err = os.RemoveAll(targetTest)
	assert.NoError(t, err)
}

func TestInlineKeylessNFSValidation(t *testing.T) {
	tests := []struct {
		name        string
		server      string
		suffix      string
		errFragment string
	}{
		{
			name:        "option-like server",
			server:      "--invalid-server",
			errFragment: "invalid server",
		},
		{
			name:        "untrusted server",
			server:      "other.example.com",
			errFragment: "hostname must match storage account",
		},
		{
			name:        "untrusted suffix",
			suffix:      "example.com",
			errFragment: "configured Azure cloud",
		},
		{
			name:   "normalized server",
			server: "https://ACCOUNT.blob.core.windows.net:443/",
		},
		{
			name: "default server",
		},
	}
	for _, operation := range []string{"stage", "publish"} {
		t.Run(operation, func(t *testing.T) {
			for _, test := range tests {
				t.Run(test.name, func(t *testing.T) {
					t.Setenv("AZURE_ENDPOINT_OVERRIDE", "")
					target := t.TempDir()
					volumeContext := map[string]string{
						ephemeralField:        trueValue,
						storageAccountField:   "account",
						containerNameField:    "container",
						protocolField:         NFS,
						mountPermissionsField: "0755",
					}
					if test.server != "" {
						volumeContext[serverNameField] = test.server
					}
					if test.suffix != "" {
						volumeContext[storageEndpointSuffixField] = test.suffix
					}
					volumeCapability := &csi.VolumeCapability{
						AccessMode: &csi.VolumeCapability_AccessMode{
							Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER,
						},
					}
					d := NewFakeDriver()
					d.cloud.ResourceGroup = "rg"
					d.enableAznfsMount = true
					d.allowInlineVolumeKeyAccessWithIdentity = true
					fm := &fakeMounter{}
					d.mounter = &mount.SafeFormatAndMount{
						Interface: fm,
						Exec:      &testingexec.FakeExec{},
					}

					var err error
					if operation == "publish" {
						_, err = d.NodePublishVolume(context.Background(), &csi.NodePublishVolumeRequest{
							VolumeId:         "inline-vol",
							TargetPath:       target,
							VolumeCapability: volumeCapability,
							VolumeContext:    volumeContext,
						})
					} else {
						_, err = d.NodeStageVolume(context.Background(), &csi.NodeStageVolumeRequest{
							VolumeId:          "inline-vol",
							StagingTargetPath: target,
							VolumeCapability:  volumeCapability,
							VolumeContext:     volumeContext,
						})
					}
					if test.errFragment != "" {
						assert.Equal(t, codes.InvalidArgument, status.Code(err))
						assert.ErrorContains(t, err, test.errFragment)
						assert.Empty(t, fm.mountSources, "invalid inline volume must not reach mount")
						return
					}
					assert.NoError(t, err)
					assert.Equal(t, []string{"account.blob.core.windows.net:/account/container"}, fm.mountSources)
				})
			}
		})
	}
}

func TestNodeStageVolume(t *testing.T) {
	volumeCap := csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER}
	testCases := []struct {
		name     string
		testFunc func(t *testing.T)
	}{
		{
			name: "Volume ID missing",
			testFunc: func(t *testing.T) {
				req := &csi.NodeStageVolumeRequest{}
				d := NewFakeDriver()
				_, err := d.NodeStageVolume(context.TODO(), req)
				expectedErr := status.Error(codes.InvalidArgument, "Volume ID missing in request")
				if !reflect.DeepEqual(err, expectedErr) {
					t.Errorf("actualErr: (%v), expectedErr: (%v)", err, expectedErr)
				}
			},
		},
		{
			name: "Staging target not provided",
			testFunc: func(t *testing.T) {
				req := &csi.NodeStageVolumeRequest{
					VolumeId: "unit-test",
				}
				d := NewFakeDriver()
				_, err := d.NodeStageVolume(context.TODO(), req)
				expectedErr := status.Error(codes.InvalidArgument, "Staging target not provided")
				if !reflect.DeepEqual(err, expectedErr) {
					t.Errorf("actualErr: (%v), expectedErr: (%v)", err, expectedErr)
				}
			},
		},
		{
			name: "Volume capability missing",
			testFunc: func(t *testing.T) {
				req := &csi.NodeStageVolumeRequest{
					VolumeId:          "unit-test",
					StagingTargetPath: "unit-test",
				}
				d := NewFakeDriver()
				_, err := d.NodeStageVolume(context.TODO(), req)
				expectedErr := status.Error(codes.InvalidArgument, "Volume capability not provided")
				if !reflect.DeepEqual(err, expectedErr) {
					t.Errorf("actualErr: (%v), expectedErr: (%v)", err, expectedErr)
				}
			},
		},
		{
			name: "Volume operation in progress",
			testFunc: func(t *testing.T) {
				req := &csi.NodeStageVolumeRequest{
					VolumeId:          "unit-test",
					StagingTargetPath: "unit-test",
					VolumeCapability:  &csi.VolumeCapability{AccessMode: &volumeCap},
				}
				d := NewFakeDriver()
				d.volumeLocks.TryAcquire(fmt.Sprintf("%s-%s", "unit-test", "unit-test"))
				defer d.volumeLocks.Release(fmt.Sprintf("%s-%s", "unit-test", "unit-test"))
				_, err := d.NodeStageVolume(context.TODO(), req)
				expectedErr := status.Error(codes.Aborted, fmt.Sprintf(volumeOperationAlreadyExistsFmt, "unit-test"))
				if !reflect.DeepEqual(err, expectedErr) {
					t.Errorf("actualErr: (%v), expectedErr: (%v)", err, expectedErr)
				}
			},
		},
		{
			name: "[Error] ephemeral volume rejects non-ASCII attribute keys",
			testFunc: func(t *testing.T) {
				req := &csi.NodeStageVolumeRequest{
					VolumeId:          "unit-test",
					StagingTargetPath: "unit-test",
					VolumeCapability:  &csi.VolumeCapability{AccessMode: &volumeCap},
					VolumeContext: map[string]string{
						ephemeralField:      trueValue,
						storageAccountField: "victim-account",
						"ſtorageAccount":    "decoy",
					},
				}
				d := NewFakeDriver()
				_, err := d.NodeStageVolume(context.TODO(), req)
				expectedErr := status.Error(codes.InvalidArgument,
					`NodeStageVolume: invalid volume attribute key "ſtorageAccount": only ASCII characters are allowed`)
				if !reflect.DeepEqual(err, expectedErr) {
					t.Errorf("actualErr: (%v), expectedErr: (%v)", err, expectedErr)
				}
			},
		},
		{
			name: "persistent volume keeps existing behavior for non-ASCII attribute keys",
			testFunc: func(t *testing.T) {
				// No ephemeralField, so the ASCII guard must not run. The request is
				// made to fail later on mountPermissions instead, which proves the
				// non-ASCII key was accepted rather than rejected up front.
				req := &csi.NodeStageVolumeRequest{
					VolumeId:          "unit-test",
					StagingTargetPath: "unit-test",
					VolumeCapability:  &csi.VolumeCapability{AccessMode: &volumeCap},
					VolumeContext: map[string]string{
						"ſtorageAccount":      "decoy",
						mountPermissionsField: "07ab",
					},
				}
				d := NewFakeDriver()
				_, err := d.NodeStageVolume(context.TODO(), req)
				expectedErr := status.Error(codes.InvalidArgument, fmt.Sprintf("invalid mountPermissions %s", "07ab"))
				if !reflect.DeepEqual(err, expectedErr) {
					t.Errorf("actualErr: (%v), expectedErr: (%v)", err, expectedErr)
				}
			},
		},
		{
			name: "[Error] invalid mountPermissions",
			testFunc: func(t *testing.T) {
				req := &csi.NodeStageVolumeRequest{
					VolumeId:          "unit-test",
					StagingTargetPath: "unit-test",
					VolumeCapability:  &csi.VolumeCapability{AccessMode: &volumeCap},
					VolumeContext: map[string]string{
						mountPermissionsField: "07ab",
					},
				}
				d := NewFakeDriver()
				_, err := d.NodeStageVolume(context.TODO(), req)
				expectedErr := status.Error(codes.InvalidArgument, fmt.Sprintf("invalid mountPermissions %s", "07ab"))
				if !reflect.DeepEqual(err, expectedErr) {
					t.Errorf("actualErr: (%v), expectedErr: (%v)", err, expectedErr)
				}
			},
		},
		{
			name: "[Error] Invalid fsGroupChangePolicy",
			testFunc: func(t *testing.T) {
				req := &csi.NodeStageVolumeRequest{
					VolumeId:          "unit-test",
					StagingTargetPath: "unit-test",
					VolumeCapability:  &csi.VolumeCapability{AccessMode: &volumeCap},
					VolumeContext: map[string]string{
						fsGroupChangePolicyField: "test_fsGroupChangePolicy",
					},
				}
				d := NewFakeDriver()
				_, err := d.NodeStageVolume(context.TODO(), req)
				expectedErr := status.Error(codes.InvalidArgument, "fsGroupChangePolicy(test_fsGroupChangePolicy) is not supported, supported fsGroupChangePolicy list: [None Always OnRootMismatch]")
				if !reflect.DeepEqual(err, expectedErr) {
					t.Errorf("actualErr: (%v), expectedErr: (%v)", err, expectedErr)
				}
			},
		},
		{
			name: "[Error] Could not mount to target",
			testFunc: func(t *testing.T) {
				req := &csi.NodeStageVolumeRequest{
					VolumeId:          "unit-test",
					StagingTargetPath: "error_is_likely",
					VolumeCapability:  &csi.VolumeCapability{AccessMode: &volumeCap},
					VolumeContext: map[string]string{
						mountPermissionsField: "0755",
					},
				}
				d := NewFakeDriver()
				fakeMounter := &fakeMounter{}
				fakeExec := &testingexec.FakeExec{}
				d.mounter = &mount.SafeFormatAndMount{
					Interface: fakeMounter,
					Exec:      fakeExec,
				}
				_, err := d.NodeStageVolume(context.TODO(), req)
				expectedErr := status.Error(codes.Internal, fmt.Sprintf("Could not mount target %q: %v", req.StagingTargetPath, fmt.Errorf("fake IsLikelyNotMountPoint: fake error")))
				if !reflect.DeepEqual(err, expectedErr) {
					t.Errorf("actualErr: (%v), expectedErr: (%v)", err, expectedErr)
				}
			},
		},
		{
			name: "protocol = nfs",
			testFunc: func(t *testing.T) {
				req := &csi.NodeStageVolumeRequest{
					VolumeId:          "rg#acc#cont#ns",
					StagingTargetPath: targetTest,
					VolumeCapability:  &csi.VolumeCapability{AccessMode: &volumeCap},
					VolumeContext: map[string]string{
						mountPermissionsField: "0755",
						protocolField:         "nfs",
					},
					Secrets: map[string]string{},
				}
				d := NewFakeDriver()
				//d.cloud = provider.GetTestCloud(gomock.NewController(t))
				d.cloud.ResourceGroup = "rg"
				d.enableBlobMockMount = true
				fakeMounter := &fakeMounter{}
				fakeExec := &testingexec.FakeExec{}
				d.mounter = &mount.SafeFormatAndMount{
					Interface: fakeMounter,
					Exec:      fakeExec,
				}

				_, err := d.NodeStageVolume(context.TODO(), req)
				//expectedErr := nil
				if !reflect.DeepEqual(err, nil) {
					t.Errorf("actualErr: (%v), expectedErr: (%v)", err, nil)
				}
			},
		},
		{
			name: "protocol = nfs with volumeMountGroup triggers SetVolumeOwnership",
			testFunc: func(t *testing.T) {
				req := &csi.NodeStageVolumeRequest{
					VolumeId:          "rg#acc#cont#ns",
					StagingTargetPath: targetTest,
					VolumeCapability: &csi.VolumeCapability{
						AccessMode: &volumeCap,
						AccessType: &csi.VolumeCapability_Mount{
							Mount: &csi.VolumeCapability_MountVolume{
								VolumeMountGroup: "invalid-gid",
							},
						},
					},
					VolumeContext: map[string]string{
						mountPermissionsField:    "0755",
						protocolField:            "nfs",
						fsGroupChangePolicyField: "OnRootMismatch",
					},
					Secrets: map[string]string{},
				}
				d := NewFakeDriver()
				d.cloud.ResourceGroup = "rg"
				d.enableBlobMockMount = true
				fakeMounter := &fakeMounter{}
				fakeExec := &testingexec.FakeExec{}
				d.mounter = &mount.SafeFormatAndMount{
					Interface: fakeMounter,
					Exec:      fakeExec,
				}

				_, err := d.NodeStageVolume(context.TODO(), req)
				// "invalid-gid" cannot be parsed as an integer, so SetVolumeOwnership
				// deterministically fails with a conversion error.
				assert.Error(t, err)
				assert.Contains(t, err.Error(), "SetVolumeOwnership")
			},
		},
		{
			name: "BlobMockMount Enabled",
			testFunc: func(t *testing.T) {
				req := &csi.NodeStageVolumeRequest{
					VolumeId:          "rg#acc#cont#ns",
					StagingTargetPath: targetTest,
					VolumeCapability:  &csi.VolumeCapability{AccessMode: &volumeCap},
					VolumeContext: map[string]string{
						mountPermissionsField: "0755",
						protocolField:         "protocol",
					},
					Secrets: map[string]string{},
				}
				d := NewFakeDriver()
				//d.cloud = provider.GetTestCloud(gomock.NewController(t))
				d.cloud.ResourceGroup = "rg"
				d.enableBlobMockMount = true
				fakeMounter := &fakeMounter{}
				fakeExec := &testingexec.FakeExec{}
				d.mounter = &mount.SafeFormatAndMount{
					Interface: fakeMounter,
					Exec:      fakeExec,
				}

				keyList := make([]*armstorage.AccountKey, 1)
				fakeKey := "fakeKey"
				fakeValue := "fakeValue"
				keyList[0] = (&armstorage.AccountKey{
					KeyName: &fakeKey,
					Value:   &fakeValue,
				})
				mockStorageAccountsClient := NewMockSAClient(context.Background(), gomock.NewController(t), "subID", "unit-test", "unit-test", keyList)
				d.cloud.ComputeClientFactory = mock_azclient.NewMockClientFactory(gomock.NewController(t))
				d.cloud.ComputeClientFactory.(*mock_azclient.MockClientFactory).EXPECT().GetAccountClient().Return(mockStorageAccountsClient).AnyTimes()
				d.cloud.ComputeClientFactory.(*mock_azclient.MockClientFactory).EXPECT().GetAccountClientForSub(gomock.Any()).Return(mockStorageAccountsClient, nil).AnyTimes()

				_, err := d.NodeStageVolume(context.TODO(), req)
				//expectedErr := nil
				if !reflect.DeepEqual(err, nil) {
					t.Errorf("actualErr: (%v), expectedErr: (%v)", err, nil)
				}
			},
		},
		{
			name: "non-inline MSI volume preserves custom server and suffix",
			testFunc: func(t *testing.T) {
				req := &csi.NodeStageVolumeRequest{
					VolumeId:          "rg#acc#cont#ns",
					StagingTargetPath: targetTest,
					VolumeCapability:  &csi.VolumeCapability{AccessMode: &volumeCap},
					VolumeContext: map[string]string{
						containerNameField:         "MyContainer",
						mountPermissionsField:      "0755",
						protocolField:              "fuse2",
						serverNameField:            "192.0.2.10",
						storageEndpointSuffixField: "example.com",
						storageAuthTypeField:       storageAuthTypeMSI,
					},
					Secrets: map[string]string{
						accountKeyField: "fakeKey",
					},
				}
				d := NewFakeDriver()
				d.cloud.ResourceGroup = "rg"
				d.enableBlobMockMount = true
				fakeMounter := &fakeMounter{}
				fakeExec := &testingexec.FakeExec{}
				d.mounter = &mount.SafeFormatAndMount{
					Interface: fakeMounter,
					Exec:      fakeExec,
				}

				_, err := d.NodeStageVolume(context.TODO(), req)
				if err != nil {
					t.Errorf("actualErr: (%v), expectedErr: (%v)", err, nil)
				}
			},
		},
		{
			name: "non-inline volume preserves high block-cache parallelism",
			testFunc: func(t *testing.T) {
				req := &csi.NodeStageVolumeRequest{
					VolumeId:          "rg#acc#cont#ns",
					StagingTargetPath: targetTest,
					VolumeCapability: &csi.VolumeCapability{
						AccessMode: &volumeCap,
						AccessType: &csi.VolumeCapability_Mount{
							Mount: &csi.VolumeCapability_MountVolume{
								MountFlags: []string{"--block-cache-parallelism=129"},
							},
						},
					},
					VolumeContext: map[string]string{
						mountPermissionsField: "0755",
						protocolField:         "fuse2",
					},
					Secrets: map[string]string{
						accountKeyField: "fakeKey",
					},
				}
				d := NewFakeDriver()
				d.cloud.ResourceGroup = "rg"
				d.enableBlobMockMount = true
				fakeMounter := &fakeMounter{}
				fakeExec := &testingexec.FakeExec{}
				d.mounter = &mount.SafeFormatAndMount{
					Interface: fakeMounter,
					Exec:      fakeExec,
				}

				_, err := d.NodeStageVolume(context.TODO(), req)
				if err != nil {
					t.Fatalf("expected non-inline option to remain supported: %v", err)
				}
			},
		},
		{
			name: "non-inline volume preserves preload",
			testFunc: func(t *testing.T) {
				req := &csi.NodeStageVolumeRequest{
					VolumeId:          "rg#acc#cont#ns",
					StagingTargetPath: targetTest,
					VolumeCapability: &csi.VolumeCapability{
						AccessMode: &volumeCap,
						AccessType: &csi.VolumeCapability_Mount{
							Mount: &csi.VolumeCapability_MountVolume{
								MountFlags: []string{"--preload"},
							},
						},
					},
					VolumeContext: map[string]string{
						mountPermissionsField: "0755",
						protocolField:         "fuse2",
					},
					Secrets: map[string]string{
						accountKeyField: "fakeKey",
					},
				}
				d := NewFakeDriver()
				d.cloud.ResourceGroup = "rg"
				d.enableBlobMockMount = true
				fakeMounter := &fakeMounter{}
				fakeExec := &testingexec.FakeExec{}
				d.mounter = &mount.SafeFormatAndMount{
					Interface: fakeMounter,
					Exec:      fakeExec,
				}

				_, err := d.NodeStageVolume(context.TODO(), req)
				if err != nil {
					t.Fatalf("expected non-inline preload to remain supported: %v", err)
				}
			},
		},
		{
			name: "[Error] inline volume rejects preload with persistent volume guidance",
			testFunc: func(t *testing.T) {
				req := &csi.NodeStageVolumeRequest{
					VolumeId:          "rg#acc#cont#ns",
					StagingTargetPath: targetTest,
					VolumeCapability:  &csi.VolumeCapability{AccessMode: &volumeCap},
					VolumeContext: map[string]string{
						ephemeralField:        "true",
						containerNameField:    "container",
						mountOptionsField:     "--preload",
						mountPermissionsField: "0755",
						protocolField:         "fuse2",
					},
					Secrets: map[string]string{
						accountKeyField: "fakeKey",
					},
				}
				d := NewFakeDriver()
				d.cloud.ResourceGroup = "rg"
				d.enableBlobMockMount = true
				fakeMounter := &fakeMounter{}
				fakeExec := &testingexec.FakeExec{}
				d.mounter = &mount.SafeFormatAndMount{
					Interface: fakeMounter,
					Exec:      fakeExec,
				}

				_, err := d.NodeStageVolume(context.TODO(), req)
				if status.Code(err) != codes.InvalidArgument {
					t.Fatalf("expected codes.InvalidArgument, got: %v", err)
				}
				if !strings.Contains(err.Error(), "use a StorageClass-based persistent volume instead") {
					t.Fatalf("expected persistent volume guidance, got: %v", err)
				}
			},
		},
		{
			name: "[Error] inline volume rejects high block-cache parallelism",
			testFunc: func(t *testing.T) {
				req := &csi.NodeStageVolumeRequest{
					VolumeId:          "rg#acc#cont#ns",
					StagingTargetPath: targetTest,
					VolumeCapability:  &csi.VolumeCapability{AccessMode: &volumeCap},
					VolumeContext: map[string]string{
						ephemeralField:        "true",
						containerNameField:    "container",
						mountOptionsField:     "--block-cache-parallelism=129",
						mountPermissionsField: "0755",
						protocolField:         "fuse2",
					},
					Secrets: map[string]string{
						accountKeyField: "fakeKey",
					},
				}
				d := NewFakeDriver()
				d.cloud.ResourceGroup = "rg"
				d.enableBlobMockMount = true
				fakeMounter := &fakeMounter{}
				fakeExec := &testingexec.FakeExec{}
				d.mounter = &mount.SafeFormatAndMount{
					Interface: fakeMounter,
					Exec:      fakeExec,
				}

				_, err := d.NodeStageVolume(context.TODO(), req)
				if status.Code(err) != codes.InvalidArgument {
					t.Fatalf("expected codes.InvalidArgument, got: %v", err)
				}
				if !strings.Contains(err.Error(), "between 1 and 128") {
					t.Fatalf("expected inline parallelism limit error, got: %v", err)
				}
			},
		},
		{
			name: "[Error] conflicting case-variant volume attribute keys are rejected for inline volumes",
			testFunc: func(t *testing.T) {
				req := &csi.NodeStageVolumeRequest{
					VolumeId:          "rg#acc#cont#ns",
					StagingTargetPath: targetTest,
					VolumeCapability:  &csi.VolumeCapability{AccessMode: &volumeCap},
					VolumeContext: map[string]string{
						ephemeralField:        "true",
						"clientid":            "value-a",
						"ClientID":            "value-b",
						containerNameField:    "testcontainer",
						mountPermissionsField: "0755",
						protocolField:         "fuse2",
					},
				}
				d := NewFakeDriver()
				d.cloud.ResourceGroup = "rg"

				_, err := d.NodeStageVolume(context.TODO(), req)
				if err == nil {
					t.Fatal("expected InvalidArgument error for conflicting case-variant keys, got nil")
				}
				if status.Code(err) != codes.InvalidArgument {
					t.Fatalf("expected codes.InvalidArgument, got: %v", err)
				}
			},
		},
		{
			name: "[Error] conflicting case-variant volume attribute keys are rejected for StorageClass-backed volumes",
			testFunc: func(t *testing.T) {
				req := &csi.NodeStageVolumeRequest{
					VolumeId:          "rg#acc#cont#ns",
					StagingTargetPath: targetTest,
					VolumeCapability:  &csi.VolumeCapability{AccessMode: &volumeCap},
					VolumeContext: map[string]string{
						"clientid":            "value-a",
						"ClientID":            "value-b",
						containerNameField:    "testcontainer",
						mountPermissionsField: "0755",
						protocolField:         "fuse2",
					},
				}
				d := NewFakeDriver()
				d.cloud.ResourceGroup = "rg"

				_, err := d.NodeStageVolume(context.TODO(), req)
				if err == nil {
					t.Fatal("expected InvalidArgument error for conflicting case-variant keys, got nil")
				}
				if status.Code(err) != codes.InvalidArgument {
					t.Fatalf("expected codes.InvalidArgument, got: %v", err)
				}
			},
		},
		{
			name: "[Error] inline volume with IP server is rejected",
			testFunc: func(t *testing.T) {
				req := &csi.NodeStageVolumeRequest{
					VolumeId:          "rg#acc#cont#ns",
					StagingTargetPath: targetTest,
					VolumeCapability:  &csi.VolumeCapability{AccessMode: &volumeCap},
					VolumeContext: map[string]string{
						ephemeralField:        "true",
						containerNameField:    "container",
						mountPermissionsField: "0755",
						protocolField:         "fuse2",
						serverNameField:       "192.0.2.10",
						storageAuthTypeField:  storageAuthTypeMSI,
					},
					Secrets: map[string]string{
						accountKeyField: "fakeKey",
					},
				}
				d := NewFakeDriver()
				d.cloud.ResourceGroup = "rg"
				fakeMounter := &fakeMounter{}
				fakeExec := &testingexec.FakeExec{}
				d.mounter = &mount.SafeFormatAndMount{
					Interface: fakeMounter,
					Exec:      fakeExec,
				}

				_, err := d.NodeStageVolume(context.TODO(), req)
				if status.Code(err) != codes.InvalidArgument {
					t.Fatalf("expected codes.InvalidArgument, got: %v", err)
				}
				if !strings.Contains(err.Error(), "IP addresses are not allowed") {
					t.Fatalf("expected error to reject IP addresses, got: %v", err)
				}
			},
		},
		{
			name: "[Error] inline volume with untrusted storage endpoint suffix is rejected",
			testFunc: func(t *testing.T) {
				req := &csi.NodeStageVolumeRequest{
					VolumeId:          "rg#acc#cont#ns",
					StagingTargetPath: targetTest,
					VolumeCapability:  &csi.VolumeCapability{AccessMode: &volumeCap},
					VolumeContext: map[string]string{
						ephemeralField:             "true",
						containerNameField:         "container",
						mountPermissionsField:      "0755",
						protocolField:              "fuse2",
						storageEndpointSuffixField: "example.com",
						storageAuthTypeField:       storageAuthTypeMSI,
					},
					Secrets: map[string]string{
						accountKeyField: "fakeKey",
					},
				}
				d := NewFakeDriver()
				d.cloud.ResourceGroup = "rg"
				fakeMounter := &fakeMounter{}
				fakeExec := &testingexec.FakeExec{}
				d.mounter = &mount.SafeFormatAndMount{
					Interface: fakeMounter,
					Exec:      fakeExec,
				}

				_, err := d.NodeStageVolume(context.TODO(), req)
				if status.Code(err) != codes.InvalidArgument {
					t.Fatalf("expected codes.InvalidArgument, got: %v", err)
				}
				if !strings.Contains(err.Error(), "configured Azure cloud") {
					t.Fatalf("expected error to reject untrusted endpoint suffix, got: %v", err)
				}
			},
		},
		{
			name: "inline volume accepts private Azure DNS zone endpoint",
			testFunc: func(t *testing.T) {
				req := &csi.NodeStageVolumeRequest{
					VolumeId:          "rg#acc#cont#ns",
					StagingTargetPath: targetTest,
					VolumeCapability:  &csi.VolumeCapability{AccessMode: &volumeCap},
					VolumeContext: map[string]string{
						ephemeralField:        "true",
						containerNameField:    "container",
						mountPermissionsField: "0755",
						protocolField:         "nfs",
						serverNameField: "acc.z22.privatelink." +
							"blob.storage.azure.net",
						storageEndpointSuffixField: ".CORE.WINDOWS.NET.",
						storageAuthTypeField:       storageAuthTypeMSI,
					},
				}
				d := NewFakeDriver()
				d.cloud.ResourceGroup = "rg"
				d.enableBlobMockMount = true
				fakeMounter := &fakeMounter{}
				fakeExec := &testingexec.FakeExec{}
				d.mounter = &mount.SafeFormatAndMount{
					Interface: fakeMounter,
					Exec:      fakeExec,
				}

				_, err := d.NodeStageVolume(context.TODO(), req)
				if err != nil {
					t.Fatalf(
						"expected private Azure DNS zone endpoint, got: %v",
						err,
					)
				}
			},
		},
		{
			name: "[Error] inline volume rejects untrusted server and suffix for every auth type",
			testFunc: func(t *testing.T) {
				// An omitted or non-canonical auth type still lets blobfuse2
				// select MSI, so validation must not depend on it.
				// "" means AzureStorageAuthType is omitted.
				authTypes := []string{"", "4", storageAuthTypeMSI, "key", "SAS", "spn"}
				overrides := map[string]struct {
					attrib      map[string]string
					errFragment string
				}{
					"server": {
						attrib: map[string]string{
							serverNameField: "https://other.example.com/",
						},
						errFragment: "hostname must match storage account",
					},
					"storageEndpointSuffix": {
						attrib: map[string]string{
							storageEndpointSuffixField: "example.com",
						},
						errFragment: "configured Azure cloud",
					},
				}
				for _, authType := range authTypes {
					for overrideName, override := range overrides {
						t.Run(fmt.Sprintf("authType=%q/%s", authType, overrideName), func(t *testing.T) {
							volumeContext := map[string]string{
								ephemeralField:        "true",
								containerNameField:    "container",
								mountPermissionsField: "0755",
								protocolField:         "fuse2",
							}
							if authType != "" {
								volumeContext[storageAuthTypeField] = authType
							}
							for k, v := range override.attrib {
								volumeContext[k] = v
							}
							req := &csi.NodeStageVolumeRequest{
								VolumeId:          "rg#acc#cont#ns",
								StagingTargetPath: targetTest,
								VolumeCapability:  &csi.VolumeCapability{AccessMode: &volumeCap},
								VolumeContext:     volumeContext,
								Secrets: map[string]string{
									accountKeyField: "fakeKey",
								},
							}
							d := NewFakeDriver()
							d.cloud.ResourceGroup = "rg"
							d.enableBlobMockMount = true
							d.mounter = &mount.SafeFormatAndMount{
								Interface: &fakeMounter{},
								Exec:      &testingexec.FakeExec{},
							}

							_, err := d.NodeStageVolume(context.TODO(), req)
							if status.Code(err) != codes.InvalidArgument {
								t.Fatalf("expected codes.InvalidArgument, got: %v", err)
							}
							if !strings.Contains(err.Error(), override.errFragment) {
								t.Fatalf("expected error containing %q, got: %v", override.errFragment, err)
							}
						})
					}
				}
			},
		},
		{
			name: "[Error] inline volume with invalid containerName is rejected",
			testFunc: func(t *testing.T) {
				req := &csi.NodeStageVolumeRequest{
					VolumeId:          "rg#acc#cont#ns",
					StagingTargetPath: targetTest,
					VolumeCapability:  &csi.VolumeCapability{AccessMode: &volumeCap},
					VolumeContext: map[string]string{
						ephemeralField:        "true",
						containerNameField:    "MyContainer",
						mountPermissionsField: "0755",
						protocolField:         "fuse2",
					},
					Secrets: map[string]string{
						accountKeyField: "fakeKey",
					},
				}
				d := NewFakeDriver()
				d.cloud.ResourceGroup = "rg"
				fakeMounter := &fakeMounter{}
				fakeExec := &testingexec.FakeExec{}
				d.mounter = &mount.SafeFormatAndMount{
					Interface: fakeMounter,
					Exec:      fakeExec,
				}

				_, err := d.NodeStageVolume(context.TODO(), req)
				if err == nil {
					t.Fatal("expected InvalidArgument error for inline volume with invalid containerName, got nil")
				}
				if status.Code(err) != codes.InvalidArgument {
					t.Fatalf("expected codes.InvalidArgument, got: %v", err)
				}
				if !strings.Contains(err.Error(), "invalid containerName") {
					t.Fatalf("expected error to mention invalid containerName, got: %v", err)
				}
			},
		},
		{
			name: "[Error] inline NFS volume with invalid containerName is rejected",
			testFunc: func(t *testing.T) {
				req := &csi.NodeStageVolumeRequest{
					VolumeId:          "rg#acc#cont#ns",
					StagingTargetPath: targetTest,
					VolumeCapability:  &csi.VolumeCapability{AccessMode: &volumeCap},
					VolumeContext: map[string]string{
						ephemeralField:        "true",
						containerNameField:    "MyContainer",
						mountPermissionsField: "0755",
						protocolField:         "nfs",
					},
					Secrets: map[string]string{},
				}
				d := NewFakeDriver()
				d.cloud.ResourceGroup = "rg"
				fakeMounter := &fakeMounter{}
				fakeExec := &testingexec.FakeExec{}
				d.mounter = &mount.SafeFormatAndMount{
					Interface: fakeMounter,
					Exec:      fakeExec,
				}

				_, err := d.NodeStageVolume(context.TODO(), req)
				if err == nil {
					t.Fatal("expected InvalidArgument error for inline NFS volume with invalid containerName, got nil")
				}
				if status.Code(err) != codes.InvalidArgument {
					t.Fatalf("expected codes.InvalidArgument, got: %v", err)
				}
				if !strings.Contains(err.Error(), "invalid containerName") {
					t.Fatalf("expected error to mention invalid containerName, got: %v", err)
				}
			},
		},
		{
			name: "[Error] inline volume with invalid storage account name makes no mount call",
			testFunc: func(t *testing.T) {
				for _, protocol := range []string{"nfs", "fuse2"} {
					for _, account := range []string{"-atnfs", "-aT", "-aN", "-ao", "-a", "a b", "acc.evil"} {
						t.Run(protocol+"/"+account, func(t *testing.T) {
							req := &csi.NodeStageVolumeRequest{
								VolumeId:          "inline-vol",
								StagingTargetPath: targetTest,
								VolumeCapability:  &csi.VolumeCapability{AccessMode: &volumeCap},
								VolumeContext: map[string]string{
									ephemeralField:        "true",
									storageAccountField:   account,
									containerNameField:    "container",
									mountPermissionsField: "0755",
									protocolField:         protocol,
									storageAuthTypeField:  storageAuthTypeMSI,
								},
								Secrets: map[string]string{
									accountKeyField: "fakeKey",
								},
							}
							d := NewFakeDriver()
							d.cloud.ResourceGroup = "rg"
							d.enableBlobMockMount = true
							fm := &fakeMounter{}
							d.mounter = &mount.SafeFormatAndMount{
								Interface: fm,
								Exec:      &testingexec.FakeExec{},
							}

							_, err := d.NodeStageVolume(context.TODO(), req)
							if status.Code(err) != codes.InvalidArgument {
								t.Fatalf("expected codes.InvalidArgument, got: %v", err)
							}
							if !strings.Contains(err.Error(), "invalid storage account name") {
								t.Fatalf("expected invalid storage account name error, got: %v", err)
							}
							if len(fm.mountSources) != 0 {
								t.Fatalf("expected no mount calls, got: %v", fm.mountSources)
							}
						})
					}
				}
			},
		},
		{
			name: "inline NFS volume with valid storage account name mounts expected source",
			testFunc: func(t *testing.T) {
				for _, account := range []string{"acc", "MyAccount01"} {
					t.Run(account, func(t *testing.T) {
						req := &csi.NodeStageVolumeRequest{
							VolumeId:          "inline-vol",
							StagingTargetPath: targetTest,
							VolumeCapability:  &csi.VolumeCapability{AccessMode: &volumeCap},
							VolumeContext: map[string]string{
								ephemeralField:        "true",
								storageAccountField:   account,
								containerNameField:    "container",
								mountPermissionsField: "0755",
								protocolField:         "nfs",
								storageAuthTypeField:  storageAuthTypeMSI,
							},
						}
						d := NewFakeDriver()
						d.cloud.ResourceGroup = "rg"
						d.enableBlobMockMount = true
						fm := &fakeMounter{}
						d.mounter = &mount.SafeFormatAndMount{
							Interface: fm,
							Exec:      &testingexec.FakeExec{},
						}

						if _, err := d.NodeStageVolume(context.TODO(), req); err != nil {
							t.Fatalf("expected success, got: %v", err)
						}
						want := []string{fmt.Sprintf("%s.blob.core.windows.net:/%s/container",
							strings.ToLower(account), account)}
						if !reflect.DeepEqual(fm.mountSources, want) {
							t.Fatalf("mount sources: got %v, want %v", fm.mountSources, want)
						}
					})
				}
			},
		},
		{
			name: "persistent volume does not apply inline storage account name validation",
			testFunc: func(t *testing.T) {
				req := &csi.NodeStageVolumeRequest{
					VolumeId:          "rg#ACC_legacy#container#ns",
					StagingTargetPath: targetTest,
					VolumeCapability:  &csi.VolumeCapability{AccessMode: &volumeCap},
					VolumeContext: map[string]string{
						mountPermissionsField: "0755",
						protocolField:         "nfs",
					},
				}
				d := NewFakeDriver()
				d.cloud.ResourceGroup = "rg"
				d.enableBlobMockMount = true
				fm := &fakeMounter{}
				d.mounter = &mount.SafeFormatAndMount{
					Interface: fm,
					Exec:      &testingexec.FakeExec{},
				}

				if _, err := d.NodeStageVolume(context.TODO(), req); err != nil {
					t.Fatalf("expected persistent volume behavior unchanged, got: %v", err)
				}
				if len(fm.mountSources) != 1 {
					t.Fatalf("expected one mount call, got: %v", fm.mountSources)
				}
			},
		},
		{
			name: "TestKnownVolumeMountGroupBypass",
			testFunc: func(t *testing.T) {
				maliciousGroups := []struct {
					name  string
					value string
				}{
					{name: "C1_whitespace_tab", value: "1000\t--tmp-path=/etc"},
					{name: "C1_whitespace_space", value: "1000 --tmp-path=/etc"},
					{name: "C2_fstab_comma_config_file", value: ",--config-file"},
					{name: "C2_fstab_comma_prefixed_gid", value: "1000,--config-file"},
					{name: "C2_fstab_comma_tmp_path", value: "0,--tmp-path=/etc/shadow"},
					{name: "negative_gid", value: "-1"},
					{name: "non_numeric", value: "root"},
				}
				for _, mg := range maliciousGroups {
					t.Run(mg.name, func(t *testing.T) {
						req := &csi.NodeStageVolumeRequest{
							VolumeId:          "rg#acc#cont#ns",
							StagingTargetPath: targetTest,
							VolumeCapability: &csi.VolumeCapability{
								AccessMode: &volumeCap,
								AccessType: &csi.VolumeCapability_Mount{
									Mount: &csi.VolumeCapability_MountVolume{
										VolumeMountGroup: mg.value,
									},
								},
							},
							VolumeContext: map[string]string{
								mountPermissionsField: "0755",
								protocolField:         "fuse2",
							},
							Secrets: map[string]string{},
						}
						d := NewFakeDriver()
						d.cloud.ResourceGroup = "rg"
						d.enableBlobMockMount = true
						fakeMounter := &fakeMounter{}
						fakeExec := &testingexec.FakeExec{}
						d.mounter = &mount.SafeFormatAndMount{
							Interface: fakeMounter,
							Exec:      fakeExec,
						}

						keyList := make([]*armstorage.AccountKey, 1)
						fakeKey := "fakeKey"
						fakeValue := "fakeValue"
						keyList[0] = (&armstorage.AccountKey{
							KeyName: &fakeKey,
							Value:   &fakeValue,
						})
						mockStorageAccountsClient := NewMockSAClient(context.Background(), gomock.NewController(t), "subID", "unit-test", "unit-test", keyList)
						d.cloud.ComputeClientFactory = mock_azclient.NewMockClientFactory(gomock.NewController(t))
						d.cloud.ComputeClientFactory.(*mock_azclient.MockClientFactory).EXPECT().GetAccountClient().Return(mockStorageAccountsClient).AnyTimes()
						d.cloud.ComputeClientFactory.(*mock_azclient.MockClientFactory).EXPECT().GetAccountClientForSub(gomock.Any()).Return(mockStorageAccountsClient, nil).AnyTimes()

						_, err := d.NodeStageVolume(context.TODO(), req)
						if err == nil {
							t.Fatalf("expected InvalidArgument error for malicious volumeMountGroup %q, got nil", mg.value)
						}
						if status.Code(err) != codes.InvalidArgument {
							t.Fatalf("expected codes.InvalidArgument for %q, got: %v", mg.value, err)
						}
						if !strings.Contains(err.Error(), "volumeMountGroup") {
							t.Fatalf("expected error to mention volumeMountGroup for %q, got: %v", mg.value, err)
						}
					})
				}
			},
		},
		{
			name: "service account token from secrets is propagated to attrib",
			testFunc: func(t *testing.T) {
				defaultAzureOAuthTokenDir = "./blob.csi.azure.com/"
				_ = makeDir(defaultAzureOAuthTokenDir)
				defer func() { _ = os.RemoveAll(defaultAzureOAuthTokenDir) }()

				req := &csi.NodeStageVolumeRequest{
					VolumeId:          "rg#acc#cont#ns",
					StagingTargetPath: targetTest,
					VolumeCapability:  &csi.VolumeCapability{AccessMode: &volumeCap},
					VolumeContext: map[string]string{
						mountWithWITokenField:   "true",
						clientIDField:           "client-id-value",
						storageAccountNameField: "test-account",
					},
					Secrets: map[string]string{
						serviceAccountTokenField: `{"api://AzureADTokenExchange":{"token":"test-token","expirationTimestamp":"2023-01-01T00:00:00Z"}}`,
					},
				}
				d := NewFakeDriver()
				d.cloud.ResourceGroup = "rg"
				d.enableBlobMockMount = true
				fakeMounter := &fakeMounter{}
				fakeExec := &testingexec.FakeExec{}
				d.mounter = &mount.SafeFormatAndMount{
					Interface: fakeMounter,
					Exec:      fakeExec,
				}

				_, err := d.NodeStageVolume(context.TODO(), req)
				if !reflect.DeepEqual(err, nil) {
					t.Errorf("actualErr: (%v), expectedErr: (%v)", err, nil)
				}
			},
		},
		{
			name: "[Error] ephemeral volume with empty containerName is rejected",
			testFunc: func(t *testing.T) {
				req := &csi.NodeStageVolumeRequest{
					VolumeId:          "rg#acc##ns",
					StagingTargetPath: targetTest,
					VolumeCapability:  &csi.VolumeCapability{AccessMode: &volumeCap},
					VolumeContext: map[string]string{
						"csi.storage.k8s.io/ephemeral": "true",
						// containerName intentionally absent — simulates user omitting it
					},
					Secrets: map[string]string{},
				}
				d := NewFakeDriver()
				d.cloud.ResourceGroup = "rg"
				fakeMounter := &fakeMounter{}
				fakeExec := &testingexec.FakeExec{}
				d.mounter = &mount.SafeFormatAndMount{
					Interface: fakeMounter,
					Exec:      fakeExec,
				}
				_, err := d.NodeStageVolume(context.TODO(), req)
				expectedErr := status.Error(codes.InvalidArgument, "NodeStageVolume: containerName must be specified for ephemeral volumes")
				if !reflect.DeepEqual(err, expectedErr) {
					t.Errorf("actualErr: (%v), expectedErr: (%v)", err, expectedErr)
				}
			},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, tc.testFunc)
	}
}

func TestNodeUnstageVolume(t *testing.T) {
	volumeCap := csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER}
	testCases := []struct {
		name     string
		testFunc func(t *testing.T)
	}{
		{
			name: "Volume ID missing",
			testFunc: func(t *testing.T) {
				req := &csi.NodeUnstageVolumeRequest{}
				d := NewFakeDriver()
				_, err := d.NodeUnstageVolume(context.TODO(), req)
				expectedErr := status.Error(codes.InvalidArgument, "Volume ID not provided")
				if !reflect.DeepEqual(err, expectedErr) {
					t.Errorf("actualErr: (%v), expectedErr: (%v)", err, expectedErr)
				}
			},
		},
		{
			name: "staging target missing",
			testFunc: func(t *testing.T) {
				req := &csi.NodeUnstageVolumeRequest{
					VolumeId: "unit-test",
				}
				d := NewFakeDriver()
				_, err := d.NodeUnstageVolume(context.TODO(), req)
				expectedErr := status.Error(codes.InvalidArgument, "Staging target not provided")
				if !reflect.DeepEqual(err, expectedErr) {
					t.Errorf("actualErr: (%v), expectedErr: (%v)", err, expectedErr)
				}
			},
		},
		{
			name: "Volume operation in progress",
			testFunc: func(t *testing.T) {
				req := &csi.NodeStageVolumeRequest{
					VolumeId:          "unit-test",
					StagingTargetPath: "unit-test",
					VolumeCapability:  &csi.VolumeCapability{AccessMode: &volumeCap},
				}
				d := NewFakeDriver()
				d.volumeLocks.TryAcquire(fmt.Sprintf("%s-%s", "unit-test", "unit-test"))
				defer d.volumeLocks.Release(fmt.Sprintf("%s-%s", "unit-test", "unit-test"))
				_, err := d.NodeStageVolume(context.TODO(), req)
				expectedErr := status.Error(codes.Aborted, fmt.Sprintf(volumeOperationAlreadyExistsFmt, "unit-test"))
				if !reflect.DeepEqual(err, expectedErr) {
					t.Errorf("actualErr: (%v), expectedErr: (%v)", err, expectedErr)
				}
			},
		},
		{
			name: "mount point not exist ",
			testFunc: func(t *testing.T) {
				req := &csi.NodeUnstageVolumeRequest{
					VolumeId:          "unit-test",
					StagingTargetPath: "./unit-test",
				}
				d := NewFakeDriver()
				fakeMounter := &fakeMounter{}
				fakeExec := &testingexec.FakeExec{}
				d.mounter = &mount.SafeFormatAndMount{
					Interface: fakeMounter,
					Exec:      fakeExec,
				}
				_, err := d.NodeUnstageVolume(context.TODO(), req)
				expectedErr := error(nil)
				if !reflect.DeepEqual(err, expectedErr) {
					t.Errorf("actualErr: (%v), expectedErr: (%v)", err, expectedErr)
				}
			},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, tc.testFunc)
	}
}

func makeDir(pathname string) error {
	err := os.MkdirAll(pathname, os.FileMode(0755))
	if err != nil {
		if !os.IsExist(err) {
			return err
		}
	}
	return nil
}

func TestMakeDir(t *testing.T) {
	//Successfully create directory
	err := makeDir(targetTest)
	assert.NoError(t, err)

	//Failed case
	err = makeDir("./azure.go")
	var e *os.PathError
	if !errors.As(err, &e) {
		t.Errorf("Unexpected Error: %v", err)
	}

	// Remove the directory created
	err = os.RemoveAll(targetTest)
	assert.NoError(t, err)
}

func NewSafeMounter() (*mount.SafeFormatAndMount, error) {
	return &mount.SafeFormatAndMount{
		Interface: mount.New(""),
	}, nil
}

func TestNewSafeMounter(t *testing.T) {
	resp, err := NewSafeMounter()
	assert.NotNil(t, resp)
	assert.Nil(t, err)
}

func TestNodeGetVolumeStats(t *testing.T) {
	nonexistedPath := "/not/a/real/directory"
	fakePath := "/tmp/fake-volume-path"

	tests := []struct {
		desc        string
		req         *csi.NodeGetVolumeStatsRequest
		expectedErr error
	}{
		{
			desc:        "[Error] Volume ID missing",
			req:         &csi.NodeGetVolumeStatsRequest{VolumePath: targetTest},
			expectedErr: status.Error(codes.InvalidArgument, "NodeGetVolumeStats volume ID was empty"),
		},
		{
			desc:        "[Error] VolumePath missing",
			req:         &csi.NodeGetVolumeStatsRequest{VolumeId: "vol_1"},
			expectedErr: status.Error(codes.InvalidArgument, "NodeGetVolumeStats volume path was empty"),
		},
		{
			desc:        "[Error] Incorrect volume path",
			req:         &csi.NodeGetVolumeStatsRequest{VolumePath: nonexistedPath, VolumeId: "vol_1"},
			expectedErr: status.Errorf(codes.NotFound, "path /not/a/real/directory does not exist"),
		},
		{
			desc:        "[Success] Standard success",
			req:         &csi.NodeGetVolumeStatsRequest{VolumePath: fakePath, VolumeId: "vol_1"},
			expectedErr: nil,
		},
	}

	// Setup
	_ = makeDir(fakePath)
	d := NewFakeDriver()

	for _, test := range tests {
		_, err := d.NodeGetVolumeStats(context.Background(), test.req)
		//t.Errorf("[debug] error: %v\n metrics: %v", err, metrics)
		if !reflect.DeepEqual(err, test.expectedErr) {
			t.Errorf("desc: %v, expected error: %v, actual error: %v", test.desc, test.expectedErr, err)
		}
	}

	// Clean up
	err := os.RemoveAll(fakePath)
	assert.NoError(t, err)
}

func TestNodeExpandVolume(t *testing.T) {
	d := NewFakeDriver()
	req := csi.NodeExpandVolumeRequest{}
	resp, err := d.NodeExpandVolume(context.Background(), &req)
	assert.Nil(t, resp)
	if !reflect.DeepEqual(err, status.Error(codes.Unimplemented, "NodeExpandVolume is not yet implemented")) {
		t.Errorf("Unexpected error: %v", err)
	}
}

// fakeMountServiceServer implements mount_azure_blob.MountServiceServer for testing
type fakeMountServiceServer struct {
	mount_azure_blob.UnimplementedMountServiceServer
	mockOutput string
	mockError  error
}

// MountAzureBlob implements the mount service method
func (s *fakeMountServiceServer) MountAzureBlob(_ context.Context, _ *mount_azure_blob.MountAzureBlobRequest) (*mount_azure_blob.MountAzureBlobResponse, error) {
	return &mount_azure_blob.MountAzureBlobResponse{
		Output: s.mockOutput,
	}, s.mockError
}

type capabilityMountServiceServer struct {
	mount_azure_blob.UnimplementedMountServiceServer
	supported bool
	err       error
}

func (s *capabilityMountServiceServer) GetBlobfuseCapabilities(_ context.Context, _ *mount_azure_blob.BlobfuseCapabilitiesRequest) (*mount_azure_blob.BlobfuseCapabilitiesResponse, error) {
	if s.err != nil {
		return nil, s.err
	}
	return &mount_azure_blob.BlobfuseCapabilitiesResponse{DistributedCacheSupported: s.supported}, nil
}

func TestIsDistributedCacheSupportedWithProxy(t *testing.T) {
	tests := []struct {
		name      string
		server    mount_azure_blob.MountServiceServer
		supported bool
		wantError string
	}{
		{
			name:      "supported",
			server:    &capabilityMountServiceServer{supported: true},
			supported: true,
		},
		{
			name:   "unsupported",
			server: &capabilityMountServiceServer{},
		},
		{
			name:      "old proxy",
			server:    &mount_azure_blob.UnimplementedMountServiceServer{},
			wantError: "Unimplemented",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			assert.NoError(t, err)
			grpcServer := grpc.NewServer()
			mount_azure_blob.RegisterMountServiceServer(grpcServer, test.server)
			go func() {
				_ = grpcServer.Serve(listener)
			}()
			defer grpcServer.Stop()
			defer listener.Close()

			d := NewFakeDriver()
			d.enableBlobfuseProxy = true
			d.blobfuseProxyEndpoint = listener.Addr().String()
			d.blobfuseProxyConnTimeout = 5

			supported, err := d.isDistributedCacheSupported(context.Background(), Fuse2)
			if test.wantError != "" {
				assert.ErrorContains(t, err, test.wantError)
				assert.False(t, supported)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, test.supported, supported)
		})
	}
}

func TestBuildBlobfuseMountArgs(t *testing.T) {
	options := []string{
		"-o allow_other",
		"-o gid=1000",
		"-o attr_timeout=120 -o entry_timeout=120",
		"--file-cache-timeout-in-seconds=120 --use-attr-cache=true",
		"-o ro --cache-size-mb=1000",
		" --log-level\tLOG_DEBUG  ",
		"--cache-size-mb=1000 ",
		"-o", "rw",
		"",
		"--telemetry=app\u00a0team\vone",
	}
	assert.Equal(t, []string{
		"/mnt/target path",
		"-o", "allow_other",
		"-o", "gid=1000",
		"-o", "attr_timeout=120", "-o", "entry_timeout=120",
		"--file-cache-timeout-in-seconds=120", "--use-attr-cache=true",
		"-o", "ro", "--cache-size-mb=1000",
		"--log-level", "LOG_DEBUG",
		"--cache-size-mb=1000",
		"-o", "rw",
		"--telemetry=app\u00a0team\vone",
	}, buildBlobfuseMountArgs("/mnt/target path", options))
}

type negotiatingMountServiceServer struct {
	mount_azure_blob.UnimplementedMountServiceServer
	structured    bool
	capabilityErr error
	mountErr      error
	requests      chan *mount_azure_blob.MountAzureBlobRequest
}

func (s *negotiatingMountServiceServer) GetMountCapabilities(_ context.Context, _ *mount_azure_blob.MountCapabilitiesRequest) (*mount_azure_blob.MountCapabilitiesResponse, error) {
	if s.capabilityErr != nil {
		return nil, s.capabilityErr
	}
	return &mount_azure_blob.MountCapabilitiesResponse{StructuredArgsSupported: s.structured}, nil
}

func (s *negotiatingMountServiceServer) MountAzureBlob(_ context.Context, req *mount_azure_blob.MountAzureBlobRequest) (*mount_azure_blob.MountAzureBlobResponse, error) {
	s.requests <- req
	return &mount_azure_blob.MountAzureBlobResponse{Output: "mounted"}, s.mountErr
}

func TestMountBlobfuseWithProxyArgumentCompatibility(t *testing.T) {
	tests := []struct {
		name          string
		oldProxy      bool
		structured    bool
		protocol      string
		args          []string
		capabilityErr error
		mountErr      error
		wantArgs      []string
		wantLegacy    string
		wantError     string
		noMount       bool
	}{
		{
			name:       "new driver and old proxy",
			oldProxy:   true,
			protocol:   Fuse2,
			wantLegacy: "/mnt/target -o allow_other",
		},
		{
			name:       "proxy reports no structured support",
			wantLegacy: "/mnt/target -o allow_other",
		},
		{
			name:       "new driver and new proxy v1",
			structured: true,
			protocol:   Fuse,
			wantArgs:   []string{"/mnt/target", "-o", "allow_other"},
		},
		{
			name:       "new driver and new proxy v2 preserve values",
			structured: true,
			protocol:   Fuse2,
			args:       []string{"/mnt/target path", "-o", "gid=1000", "--tmp-path=/mnt/cache dir"},
			wantArgs:   []string{"mount", "/mnt/target path", "-o", "gid=1000", "--tmp-path=/mnt/cache dir"},
		},
		{
			name:       "structured request preserves empty value",
			structured: true,
			args:       []string{"/mnt/target", "--telemetry", ""},
			wantArgs:   []string{"/mnt/target", "--telemetry", ""},
		},
		{
			name:       "structured request preserves telemetry whitespace",
			structured: true,
			protocol:   Fuse2,
			args:       []string{"/mnt/target", "--telemetry=app\u00a0team\vone"},
			wantArgs:   []string{"mount", "/mnt/target", "--telemetry=app\u00a0team\vone"},
		},
		{
			name:      "old proxy cannot preserve space in value",
			oldProxy:  true,
			args:      []string{"/mnt/target", "--tmp-path=/mnt/cache dir"},
			wantError: "legacy blobfuse proxy cannot preserve mount argument",
			noMount:   true,
		},
		{
			name:      "old proxy cannot preserve whitespace in target",
			oldProxy:  true,
			args:      []string{"/mnt/target path"},
			wantError: "legacy blobfuse proxy cannot preserve mount argument",
			noMount:   true,
		},
		{
			name:      "old proxy cannot preserve tab",
			oldProxy:  true,
			args:      []string{"/mnt/target", "--telemetry=app\tteam"},
			wantError: "legacy blobfuse proxy cannot preserve mount argument",
			noMount:   true,
		},
		{
			name:      "old proxy cannot preserve newline",
			oldProxy:  true,
			args:      []string{"/mnt/target", "--telemetry=app\nteam"},
			wantError: "legacy blobfuse proxy cannot preserve mount argument",
			noMount:   true,
		},
		{
			name:      "old proxy telemetry rewrite cannot preserve non-breaking space",
			oldProxy:  true,
			protocol:  Fuse2,
			args:      []string{"/mnt/target", "--telemetry=app\u00a0team"},
			wantError: "legacy blobfuse proxy cannot preserve mount argument",
			noMount:   true,
		},
		{
			name:      "old proxy telemetry rewrite cannot preserve vertical tab",
			oldProxy:  true,
			protocol:  Fuse2,
			args:      []string{"/mnt/target", "--telemetry=app\vteam"},
			wantError: "legacy blobfuse proxy cannot preserve mount argument",
			noMount:   true,
		},
		{
			name:      "old proxy telemetry rewrite cannot preserve mixed whitespace",
			oldProxy:  true,
			protocol:  Fuse2,
			args:      []string{"/mnt/target", "--telemetry=app\u00a0team\vone"},
			wantError: "legacy blobfuse proxy cannot preserve mount argument",
			noMount:   true,
		},
		{
			name:      "old proxy cannot preserve empty argument",
			oldProxy:  true,
			args:      []string{"/mnt/target", ""},
			wantError: "legacy blobfuse proxy cannot preserve mount argument",
			noMount:   true,
		},
		{
			name:      "old proxy rejects NUL",
			oldProxy:  true,
			args:      []string{"/mnt/target", "--telemetry=app\x00team"},
			wantError: "legacy blobfuse proxy cannot preserve mount argument",
			noMount:   true,
		},
		{
			name:          "capability failure does not downgrade",
			capabilityErr: status.Error(codes.Unavailable, "probe unavailable"),
			wantError:     "probe unavailable",
			noMount:       true,
		},
		{
			name:          "capability cancellation does not downgrade",
			capabilityErr: status.Error(codes.Canceled, "probe canceled"),
			wantError:     "probe canceled",
			noMount:       true,
		},
		{
			name:       "structured mount failure does not retry legacy",
			structured: true,
			protocol:   Fuse2,
			mountErr:   status.Error(codes.Internal, "mount failed"),
			wantArgs:   []string{"mount", "/mnt/target", "-o", "allow_other"},
			wantError:  "mount failed",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			requests := make(chan *mount_azure_blob.MountAzureBlobRequest, 4)
			server := &negotiatingMountServiceServer{
				structured:    test.structured,
				capabilityErr: test.capabilityErr,
				mountErr:      test.mountErr,
				requests:      requests,
			}
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			grpcServer := grpc.NewServer()
			service := mount_azure_blob.MountService_ServiceDesc
			if test.oldProxy {
				// Model an old binary whose service has no capability RPC.
				service.Methods = service.Methods[:1]
			}
			grpcServer.RegisterService(&service, server)
			go func() { _ = grpcServer.Serve(listener) }()
			defer grpcServer.Stop()
			defer listener.Close()

			d := NewFakeDriver()
			d.blobfuseProxyEndpoint = listener.Addr().String()
			d.blobfuseProxyConnTimeout = 5
			args := test.args
			if args == nil {
				args = []string{"/mnt/target", "-o", "allow_other"}
			}
			authEnv := []string{"AZURE_STORAGE_ACCOUNT=test"}
			output, err := d.mountBlobfuseWithProxy(context.Background(), args, test.protocol, authEnv)
			if test.wantError != "" {
				assert.ErrorContains(t, err, test.wantError)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, "mounted", output)
			}
			if test.noMount {
				assert.Empty(t, requests)
				return
			}
			select {
			case req := <-requests:
				assert.Equal(t, test.wantArgs, req.GetArgs())
				assert.Equal(t, test.wantLegacy, req.GetMountArgs())
				assert.Equal(t, authEnv, req.GetAuthEnv())
				assert.Equal(t, test.protocol, req.GetProtocol())
			default:
				t.Fatal("proxy did not receive a mount request")
			}
			assert.Empty(t, requests, "mount must not be retried using another format")
		})
	}
}

func TestMountBlobfuseWithProxy(t *testing.T) {
	tests := []struct {
		desc         string
		setup        func(*testing.T) (*Driver, *grpc.Server, net.Listener)
		args         []string
		protocol     string
		authEnv      []string
		expectedOut  string
		expectedErr  error
		cleanupCheck func(*testing.T, string, error)
	}{
		{
			desc: "Success case with mock server",
			setup: func(t *testing.T) (*Driver, *grpc.Server, net.Listener) {
				// Create a mock server for the success test
				mockServer := &fakeMountServiceServer{
					mockOutput: "mock mount successful",
					mockError:  nil,
				}

				// Start a local gRPC server for testing
				lis, err := net.Listen("tcp", "127.0.0.1:0") // Use random available port
				if err != nil {
					t.Fatalf("Failed to listen: %v", err)
				}
				s := grpc.NewServer()
				mount_azure_blob.RegisterMountServiceServer(s, mockServer)

				// Start the server in a goroutine
				go func() {
					if err := s.Serve(lis); err != nil && !strings.Contains(err.Error(), "use of closed network connection") {
						t.Logf("Server exited with error: %v", err)
					}
				}()

				// Create the driver with the configured proxy
				d := NewFakeDriver()
				d.blobfuseProxyEndpoint = lis.Addr().String()
				d.blobfuseProxyConnTimeout = 5 // 5 second timeout

				return d, s, lis
			},
			args:        []string{"--tmp-path", "/tmp"},
			protocol:    "fuse",
			authEnv:     []string{"username=blob", "authkey=blob"},
			expectedOut: "mock mount successful",
			expectedErr: nil,
			cleanupCheck: func(t *testing.T, output string, err error) {
				assert.NoError(t, err)
				assert.Equal(t, "mock mount successful", output)
			},
		},
		{
			desc: "Error from MountAzureBlob",
			setup: func(t *testing.T) (*Driver, *grpc.Server, net.Listener) {
				// Create a mock server for the error test
				mockServer := &fakeMountServiceServer{
					mockOutput: "",
					mockError:  fmt.Errorf("mock mount error"),
				}

				// Start a local gRPC server for testing
				lis, err := net.Listen("tcp", "127.0.0.1:0") // Use random available port
				if err != nil {
					t.Fatalf("Failed to listen: %v", err)
				}
				s := grpc.NewServer()
				mount_azure_blob.RegisterMountServiceServer(s, mockServer)

				// Start the server in a goroutine
				go func() {
					if err := s.Serve(lis); err != nil && !strings.Contains(err.Error(), "use of closed network connection") {
						t.Logf("Server exited with error: %v", err)
					}
				}()

				// Create the driver with the configured proxy
				d := NewFakeDriver()
				d.blobfuseProxyEndpoint = lis.Addr().String()
				d.blobfuseProxyConnTimeout = 5 // 5 second timeout

				return d, s, lis
			},
			args:        []string{"--tmp-path", "/tmp"},
			protocol:    "fuse",
			authEnv:     []string{"username=blob", "authkey=blob"},
			expectedOut: "",
			expectedErr: fmt.Errorf("mock mount error"),
			cleanupCheck: func(t *testing.T, _ string, err error) {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), "mock mount error")
			},
		},
		{
			desc: "Connection error case",
			setup: func(_ *testing.T) (*Driver, *grpc.Server, net.Listener) {
				// Create the driver with a non-existent endpoint
				d := NewFakeDriver()
				d.blobfuseProxyEndpoint = "unix://non-existent-socket.sock"
				d.blobfuseProxyConnTimeout = 1 // 1 second timeout for quick failure

				// No server or listener for this test
				return d, nil, nil
			},
			args:        []string{"--tmp-path", "/tmp"},
			protocol:    "fuse",
			authEnv:     []string{"username=blob", "authkey=blob"},
			expectedOut: "",
			expectedErr: fmt.Errorf("failed to exit idle mode: invalid (non-empty) authority: non-existent-socket.sock"),
			cleanupCheck: func(t *testing.T, output string, err error) {
				assert.Error(t, err)
				assert.Empty(t, output)
				assert.Contains(t, err.Error(), "invalid (non-empty) authority: non-existent-socket.sock")
			},
		},
	}

	for _, test := range tests {
		t.Run(test.desc, func(t *testing.T) {
			// Setup the test
			d, s, lis := test.setup(t)

			// Cleanup resources if needed
			if s != nil && lis != nil {
				defer s.Stop()
				defer lis.Close()
			}

			// Run the test - call mountBlobfuseWithProxy directly
			output, err := d.mountBlobfuseWithProxy(context.Background(), test.args, test.protocol, test.authEnv)

			// Verify results
			if test.cleanupCheck != nil {
				test.cleanupCheck(t, output, err)
			}
		})
	}
}

// blockingMountServiceServer blocks in MountAzureBlob until the request
// context is cancelled, so we can verify caller-side cancellation is
// propagated through to the gRPC call.
type blockingMountServiceServer struct {
	mount_azure_blob.UnimplementedMountServiceServer
	started chan struct{}
}

func (s *blockingMountServiceServer) MountAzureBlob(ctx context.Context, _ *mount_azure_blob.MountAzureBlobRequest) (*mount_azure_blob.MountAzureBlobResponse, error) {
	close(s.started)
	<-ctx.Done()
	return nil, ctx.Err()
}

// TestMountBlobfuseWithProxy_ContextCancellation verifies that cancelling
// the context passed into mountBlobfuseWithProxy propagates to the
// MountAzureBlob gRPC call. Without context propagation the call would
// run until blobfuseProxyConnTimeout (which previously only applied to
// the dial, not to the RPC), so a hung proxy would block indefinitely.
func TestMountBlobfuseWithProxy_ContextCancellation(t *testing.T) {
	srv := &blockingMountServiceServer{started: make(chan struct{})}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}
	s := grpc.NewServer()
	mount_azure_blob.RegisterMountServiceServer(s, srv)
	go func() {
		if err := s.Serve(lis); err != nil && !strings.Contains(err.Error(), "use of closed network connection") {
			t.Logf("server exited with error: %v", err)
		}
	}()
	defer s.Stop()
	defer lis.Close()

	d := NewFakeDriver()
	d.blobfuseProxyEndpoint = lis.Addr().String()
	// Generous dial timeout so the test fails on missing cancellation,
	// not on the dial deadline expiring.
	d.blobfuseProxyConnTimeout = 30

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := d.mountBlobfuseWithProxy(ctx, []string{"--tmp-path", "/tmp"}, Fuse, []string{"username=blob"})
		done <- err
	}()

	// Wait for the server to enter MountAzureBlob, then cancel.
	select {
	case <-srv.started:
	case <-time.After(5 * time.Second):
		t.Fatal("server never received MountAzureBlob call")
	}
	cancel()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected error from cancelled MountAzureBlob, got nil")
		}
		if !strings.Contains(err.Error(), "Canceled") && !strings.Contains(err.Error(), "canceled") {
			t.Fatalf("expected context-cancelled error, got: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("mountBlobfuseWithProxy did not return after context cancellation")
	}
}

func TestMountBlobfuseInsideDriver(t *testing.T) {
	args := "--tmp-path /tmp"
	authEnv := []string{"username=blob", "authkey=blob"}
	d := NewFakeDriver()
	_, err := d.mountBlobfuseInsideDriver(args, Fuse, authEnv)
	// the error should be of type exec.ExitError
	assert.NotNil(t, err)
}

func Test_waitForMount(t *testing.T) {
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		t.Skip("Skipping test on ", runtime.GOOS)
	}

	tmpDir, err := os.MkdirTemp("", "")
	assert.NoError(t, err)
	defer os.RemoveAll(tmpDir)

	type args struct {
		path     string
		intervel time.Duration
		timeout  time.Duration
	}

	tests := []struct {
		name      string
		args      args
		wantErr   bool
		subErrMsg string
	}{
		{
			name: "test error timeout",
			args: args{
				path:     tmpDir,
				intervel: 1 * time.Millisecond,
				timeout:  10 * time.Millisecond,
			},
			wantErr:   true,
			subErrMsg: "timeout",
		},
		{
			name: "test error no such file or directory",
			args: args{
				path:     "/no/such/file/or/directory",
				intervel: 1 * time.Millisecond,
				timeout:  10 * time.Millisecond,
			},
			wantErr:   true,
			subErrMsg: "no such file or directory",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := waitForMount(tt.args.path, tt.args.intervel, tt.args.timeout)
			if (err != nil) != tt.wantErr {
				t.Errorf("waitForMount() error = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil && !strings.Contains(err.Error(), tt.subErrMsg) {
				t.Errorf("waitForMount() error = %v, wantErr %v", err, tt.subErrMsg)
			}
		})
	}
}

func TestCheckGidPresentInMountFlags(t *testing.T) {
	tests := []struct {
		desc       string
		MountFlags []string
		result     bool
	}{
		{
			desc:       "[Success] Gid present in mount flags",
			MountFlags: []string{"gid=3000"},
			result:     true,
		},
		{
			desc:       "[Success] Gid present in mount flags",
			MountFlags: []string{"-o gid=3000"},
			result:     true,
		},
		{
			desc:       "[Success] Gid not present in mount flags",
			MountFlags: []string{},
			result:     false,
		},
	}

	for _, test := range tests {
		gIDPresent := checkGidPresentInMountFlags(test.MountFlags)
		if gIDPresent != test.result {
			t.Errorf("[%s]: Expected result : %t, Actual result: %t", test.desc, test.result, gIDPresent)
		}
	}
}

func TestUseWorkloadIdentity(t *testing.T) {
	tests := []struct {
		name   string
		attrib map[string]string
		want   bool
	}{
		{
			name: "clientID present",
			attrib: map[string]string{
				clientIDField: "client-id",
			},
			want: true,
		},
		{
			name: "mountWithWIToken true",
			attrib: map[string]string{
				mountWithWITokenField: trueValue,
			},
			want: true,
		},
		{
			name: "mountWithWIToken false",
			attrib: map[string]string{
				mountWithWITokenField: "false",
			},
			want: false,
		},
		{
			name:   "no workload identity fields",
			attrib: map[string]string{},
			want:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := useWorkloadIdentity(tt.attrib); got != tt.want {
				t.Errorf("useWorkloadIdentity() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGetServiceAccountTokens(t *testing.T) {
	tests := []struct {
		name          string
		secrets       map[string]string
		volumeContext map[string]string
		expected      string
	}{
		{
			name: "token from secrets field (new behavior)",
			secrets: map[string]string{
				serviceAccountTokenField: "token-from-secrets",
			},
			volumeContext: map[string]string{
				serviceAccountTokenField: "token-from-context",
			},
			expected: "token-from-secrets",
		},
		{
			name:    "token from volume context (backward compatible)",
			secrets: map[string]string{},
			volumeContext: map[string]string{
				serviceAccountTokenField: "token-from-context",
			},
			expected: "token-from-context",
		},
		{
			name:          "no token available",
			secrets:       map[string]string{},
			volumeContext: map[string]string{},
			expected:      "",
		},
		{
			name:    "nil secrets falls back to volume context",
			secrets: nil,
			volumeContext: map[string]string{
				serviceAccountTokenField: "token-from-context",
			},
			expected: "token-from-context",
		},
		{
			name: "nil volume context with secrets",
			secrets: map[string]string{
				serviceAccountTokenField: "token-from-secrets",
			},
			volumeContext: nil,
			expected:      "token-from-secrets",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result := getServiceAccountTokens(test.secrets, test.volumeContext)
			assert.Equal(t, test.expected, result)
		})
	}
}
