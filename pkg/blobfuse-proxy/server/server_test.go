/*
Copyright 2021 The Kubernetes Authors.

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

package server

import (
	"context"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"sigs.k8s.io/blob-csi-driver/pkg/blob"
	mount_azure_blob "sigs.k8s.io/blob-csi-driver/pkg/blobfuse-proxy/pb"
)

func TestServerMountAzureBlob(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name    string
		args    string
		authEnv []string
		code    codes.Code
	}{
		{
			name:    "failed_mount",
			args:    "--hello",
			authEnv: []string{"hello"},
			code:    codes.InvalidArgument,
		},
	}

	for i := range testCases {
		tc := testCases[i]
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			mountServer := NewMountServiceServer()
			req := mount_azure_blob.MountAzureBlobRequest{
				MountArgs: tc.args,
				AuthEnv:   tc.authEnv,
			}
			res, err := mountServer.MountAzureBlob(context.Background(), &req)
			if tc.code == codes.OK {
				require.NoError(t, err)
				require.NotNil(t, res)
			} else {
				require.Error(t, err)
				require.NotNil(t, res)
			}
		})
	}
}

// fakeExecCommand is used to mock exec.Command for testing, it returns list of args
func fakeExecCommandEchoArgs(_ string, args ...string) *exec.Cmd {
	return exec.Command("echo", append([]string{"-n"}, args...)...)
}

func fakeExecCommandWithDistributedCacheHelp(_ string, _ ...string) *exec.Cmd {
	return exec.Command("echo", distributedCacheDiscoveryFlag)
}

func fakeExecCommandWithoutDistributedCacheHelp(_ string, _ ...string) *exec.Cmd {
	return exec.Command("echo", "--block-cache")
}

func fakeExecCommandFailure(_ string, _ ...string) *exec.Cmd {
	return exec.Command("sh", "-c", "echo probe-failed >&2; exit 1")
}

func TestGetBlobfuseCapabilities(t *testing.T) {
	tests := []struct {
		name      string
		exec      func(string, ...string) *exec.Cmd
		supported bool
		wantError string
	}{
		{
			name:      "distributed cache supported",
			exec:      fakeExecCommandWithDistributedCacheHelp,
			supported: true,
		},
		{
			name: "distributed cache unsupported",
			exec: fakeExecCommandWithoutDistributedCacheHelp,
		},
		{
			name:      "help probe fails",
			exec:      fakeExecCommandFailure,
			wantError: "probe-failed",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := &MountServer{exec: test.exec}
			response, err := server.GetBlobfuseCapabilities(context.Background(), &mount_azure_blob.BlobfuseCapabilitiesRequest{
				Protocol: blob.Fuse2,
			})
			if test.wantError != "" {
				require.ErrorContains(t, err, test.wantError)
				require.Nil(t, response)
				return
			}
			require.NoError(t, err)
			require.Equal(t, test.supported, response.GetDistributedCacheSupported())
		})
	}
}

func TestAddTelemetryTagToArgs(t *testing.T) {
	driverVersion = "fake-version-ut"
	t.Parallel()
	testCases := []struct {
		name         string
		args         string
		expectedArgs string
	}{
		{
			name:         "args_without_telemetry_option",
			args:         "--account-name=testaccount --container-name=testcontainer --tmp-path=/tmp/blobfuse-tmp",
			expectedArgs: "--account-name=testaccount --container-name=testcontainer --tmp-path=/tmp/blobfuse-tmp --telemetry=" + telemetryTagPrefix + driverVersion,
		},
		{
			name:         "args_with_some_telemetry_option",
			args:         "--account-name=testaccount --container-name=testcontainer --telemetry=app1-volume1 --tmp-path=/tmp/blobfuse-tmp",
			expectedArgs: "--account-name=testaccount --container-name=testcontainer --telemetry=" + telemetryTagPrefix + driverVersion + ",app1-volume1 --tmp-path=/tmp/blobfuse-tmp",
		},
		{
			name:         "args_with_csi_driver_telemetry_option",
			args:         "--account-name=testaccount --container-name=testcontainer --telemetry=" + telemetryTagPrefix + driverVersion + ",app1-volume1 --tmp-path=/tmp/blobfuse-tmp",
			expectedArgs: "--account-name=testaccount --container-name=testcontainer --telemetry=" + telemetryTagPrefix + driverVersion + ",app1-volume1 --tmp-path=/tmp/blobfuse-tmp",
		},
		{
			name:         "args_with_some_telemetry_option_only",
			args:         "--telemetry=app1-volume1",
			expectedArgs: "--telemetry=" + telemetryTagPrefix + driverVersion + ",app1-volume1",
		},
		{
			name:         "args_with_multiple_telemetry_options",
			args:         "--account-name=testaccount --container-name=testcontainer --telemetry=app1 --tmp-path=/tmp/blobfuse-tmp --telemetry=app2",
			expectedArgs: "--account-name=testaccount --container-name=testcontainer --telemetry=" + telemetryTagPrefix + driverVersion + ",app1 --tmp-path=/tmp/blobfuse-tmp --telemetry=app2",
		},
	}
	for i := range testCases {
		tc := testCases[i]

		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			actualArgs := strings.Join(addTelemetryTagToArgs(strings.Fields(tc.args)), " ")
			require.Equal(t, tc.expectedArgs, actualArgs)
		})
	}
}

func TestServerMountAzureBlob_Telemetry(t *testing.T) {
	driverVersion = "fake-version"
	t.Parallel()
	testCases := []struct {
		name                  string
		args                  string
		code                  codes.Code
		mountServer           MountServer
		areValidTelemetryArgs func(cmdArgs string) bool
	}{
		{
			name: "mount_with_telemetry_tag_blobfusev2",
			args: "--account-name=testaccount --container-name=testcontainer --telemetry=volume1-app1 --tmp-path=/tmp/blobfuse-tmp",
			mountServer: MountServer{
				blobfuseVersion: BlobfuseV2,
				exec:            fakeExecCommandEchoArgs,
			},
			code: codes.OK,
			areValidTelemetryArgs: func(cmdArgs string) bool {
				expectedTelemetryArg := "--telemetry=" + telemetryTagPrefix + driverVersion + ",volume1-app1"
				return strings.Contains(cmdArgs, expectedTelemetryArg)
			},
		},
		{
			name: "mount_without_telemetry_tag_blobfusev2",
			args: "--account-name=testaccount --container-name=testcontainer --tmp-path=/tmp/blobfuse-tmp",
			mountServer: MountServer{
				blobfuseVersion: BlobfuseV2,
				exec:            fakeExecCommandEchoArgs,
			},
			code: codes.OK,
			areValidTelemetryArgs: func(cmdArgs string) bool {
				expectedTelemetryArg := "--telemetry=" + telemetryTagPrefix + driverVersion
				return strings.Contains(cmdArgs, expectedTelemetryArg)
			},
		},
		{
			name: "mount_with_blobfusev1",
			args: "--account-name=testaccount --container-name=testcontainer --tmp-path=/tmp/blobfuse-tmp",
			mountServer: MountServer{
				blobfuseVersion: BlobfuseV1,
				exec:            fakeExecCommandEchoArgs,
			},
			code: codes.OK,
			areValidTelemetryArgs: func(cmdArgs string) bool {
				// No telemetry arg should be added for blobfuse v1
				return !strings.Contains(cmdArgs, "--telemetry=") && cmdArgs == "--account-name=testaccount --container-name=testcontainer --tmp-path=/tmp/blobfuse-tmp"
			},
		},
	}

	for i := range testCases {
		tc := testCases[i]
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := mount_azure_blob.MountAzureBlobRequest{
				MountArgs: tc.args,
				AuthEnv:   []string{},
			}
			res, err := tc.mountServer.MountAzureBlob(context.Background(), &req)
			if tc.code == codes.OK {
				require.NoError(t, err)
				require.NotNil(t, res)
				require.True(t, tc.areValidTelemetryArgs(res.Output), "telemetry args are mismatching in command args: %s", res.Output)
			} else {
				require.Error(t, err)
				require.NotNil(t, res)
			}
		})
	}
}

func TestServerMountAzureBlobArguments(t *testing.T) {
	telemetry := "--telemetry=" + telemetryTagPrefix + driverVersion
	tests := []struct {
		name    string
		version BlobfuseVersion
		request *mount_azure_blob.MountAzureBlobRequest
		binary  string
		args    []string
	}{
		{
			name:    "structured v1 preserves whitespace and literal quotes",
			version: BlobfuseV1,
			request: &mount_azure_blob.MountAzureBlobRequest{
				Args: []string{"/mnt/target path", "--tmp-path=/mnt/my cache", "--telemetry=app\tteam\none", `--example="literal"`},
			},
			binary: "blobfuse",
			args:   []string{"/mnt/target path", "--tmp-path=/mnt/my cache", "--telemetry=app\tteam\none", `--example="literal"`},
		},
		{
			name:    "structured v2 keeps mount once and updates telemetry in place",
			version: BlobfuseV1,
			request: &mount_azure_blob.MountAzureBlobRequest{
				Protocol: blob.Fuse2,
				Args:     []string{"mount", "/mnt/target path", "-o", "gid=1000", "--telemetry=app team", "--ignore-open-flags=false", "--disable-version-check=false"},
			},
			binary: "blobfuse2",
			args:   []string{"mount", "/mnt/target path", "-o", "gid=1000", telemetry + ",app team", "--ignore-open-flags=false", "--disable-version-check=false"},
		},
		{
			name:    "structured v2 telemetry rewrite preserves Unicode whitespace",
			version: BlobfuseV2,
			request: &mount_azure_blob.MountAzureBlobRequest{
				Args: []string{"mount", "/mnt/target", "--telemetry=app\u00a0team\vone"},
			},
			binary: "blobfuse2",
			args:   []string{"mount", "/mnt/target", telemetry + ",app\u00a0team\vone", "--ignore-open-flags=true", "--disable-version-check=true"},
		},
		{
			name:    "host default v2 adds mount and does not mistake values for flags",
			version: BlobfuseV2,
			request: &mount_azure_blob.MountAzureBlobRequest{
				Protocol: blob.Fuse,
				Args:     []string{"/mnt/target", "--example=--ignore-open-flags --disable-version-check --telemetry=value"},
			},
			binary: "blobfuse2",
			args:   []string{"mount", "/mnt/target", "--example=--ignore-open-flags --disable-version-check --telemetry=value", "--ignore-open-flags=true", "--disable-version-check=true", telemetry},
		},
		{
			name:    "separate telemetry value retains whitespace",
			version: BlobfuseV2,
			request: &mount_azure_blob.MountAzureBlobRequest{
				Args: []string{"/mnt/target", "--telemetry", "app team"},
			},
			binary: "blobfuse2",
			args:   []string{"mount", "/mnt/target", "--telemetry", telemetryTagPrefix + driverVersion + ",app team", "--ignore-open-flags=true", "--disable-version-check=true"},
		},
		{
			name:    "old driver and new v1 proxy",
			version: BlobfuseV1,
			request: &mount_azure_blob.MountAzureBlobRequest{
				MountArgs: "/mnt/target\t-o ro  --use-https=true",
			},
			binary: "blobfuse",
			args:   []string{"/mnt/target", "-o", "ro", "--use-https=true"},
		},
		{
			name:    "old driver and new v2 proxy",
			version: BlobfuseV2,
			request: &mount_azure_blob.MountAzureBlobRequest{
				MountArgs: "/mnt/target -o allow_other",
			},
			binary: "blobfuse2",
			args:   []string{"mount", "/mnt/target", "-o", "allow_other", "--ignore-open-flags=true", "--disable-version-check=true", telemetry},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var binary string
			var args []string
			var command *exec.Cmd
			originalArgs := append([]string(nil), test.request.GetArgs()...)
			test.request.AuthEnv = []string{"AZURE_STORAGE_ACCOUNT=test"}
			server := &MountServer{
				blobfuseVersion: test.version,
				exec: func(name string, argv ...string) *exec.Cmd {
					binary = name
					args = append([]string(nil), argv...)
					command = exec.Command("echo", "-n", "mounted")
					return command
				},
			}
			capabilities, err := server.GetMountCapabilities(context.Background(), &mount_azure_blob.MountCapabilitiesRequest{})
			require.NoError(t, err)
			require.True(t, capabilities.GetStructuredArgsSupported())
			require.Empty(t, binary, "capability negotiation must not invoke BlobFuse")
			_, err = server.MountAzureBlob(context.Background(), test.request)
			require.NoError(t, err)
			require.Equal(t, test.binary, binary)
			require.Equal(t, test.args, args)
			require.Contains(t, command.Env, "AZURE_STORAGE_ACCOUNT=test")
			require.Equal(t, originalArgs, test.request.GetArgs(), "handler must not mutate the request")
		})
	}
}

func TestServerMountAzureBlobInvalidArguments(t *testing.T) {
	tests := []struct {
		name    string
		request *mount_azure_blob.MountAzureBlobRequest
	}{
		{name: "missing arguments", request: &mount_azure_blob.MountAzureBlobRequest{}},
		{name: "empty target", request: &mount_azure_blob.MountAzureBlobRequest{Args: []string{""}}},
		{name: "NUL in argument", request: &mount_azure_blob.MountAzureBlobRequest{Args: []string{"/mnt/target", "--telemetry=app\x00team"}}},
		{name: "ambiguous formats", request: &mount_azure_blob.MountAzureBlobRequest{Args: []string{"/mnt/target"}, MountArgs: "/mnt/other"}},
		{name: "invalid structured request cannot fall back", request: &mount_azure_blob.MountAzureBlobRequest{Args: []string{""}, MountArgs: "/mnt/target"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := &MountServer{exec: func(string, ...string) *exec.Cmd {
				t.Fatal("invalid arguments must not execute a command")
				return nil
			}}
			_, err := server.MountAzureBlob(context.Background(), test.request)
			require.Equal(t, codes.InvalidArgument, status.Code(err))
		})
	}
}
