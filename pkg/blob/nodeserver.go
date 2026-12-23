/*
Copyright 2017 The Kubernetes Authors.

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
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	volumehelper "sigs.k8s.io/blob-csi-driver/pkg/util"
	azcache "sigs.k8s.io/cloud-provider-azure/pkg/cache"

	"github.com/container-storage-interface/spec/lib/go/csi"

	"k8s.io/klog/v2"
	"k8s.io/kubernetes/pkg/volume"
	"k8s.io/kubernetes/pkg/volume/util"
	mount "k8s.io/mount-utils"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"golang.org/x/net/context"
	"google.golang.org/grpc"
	mount_azure_blob "sigs.k8s.io/blob-csi-driver/pkg/blobfuse-proxy/pb"
	csiMetrics "sigs.k8s.io/blob-csi-driver/pkg/metrics"
)

const (
	waitForMountInterval = 20 * time.Millisecond
	waitForMountTimeout  = 110 * time.Second
)

type MountClient struct {
	service mount_azure_blob.MountServiceClient
}

const (
	distributedCacheDiscoveryFlag      = "--distributed-cache-discovery-endpoint"
	distributedCacheUnavailableMessage = "Distributed cache is not supported by the current BlobFuse2 binary; local block cache was selected."
)

// NewMountClient returns a new mount client
func NewMountClient(cc *grpc.ClientConn) *MountClient {
	service := mount_azure_blob.NewMountServiceClient(cc)
	return &MountClient{service}
}

// NodePublishVolume mount the volume from staging to target path
func (d *Driver) NodePublishVolume(ctx context.Context, req *csi.NodePublishVolumeRequest) (*csi.NodePublishVolumeResponse, error) {
	volCap := req.GetVolumeCapability()
	if volCap == nil {
		return nil, status.Error(codes.InvalidArgument, "Volume capability missing in request")
	}
	volumeID := req.GetVolumeId()
	if len(req.GetVolumeId()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Volume ID missing in request")
	}

	target := req.GetTargetPath()
	if len(target) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Target path not provided")
	}

	secrets := req.GetSecrets()

	mountPermissions := d.mountPermissions
	context := req.GetVolumeContext()
	ephemeral := isEphemeralVolume(context)

	// Inline volume attributes are attacker-controlled; reject non-ASCII keys
	// before any lookup or mutation so Unicode/case tricks can't bypass the
	// ephemeral-volume security guard below.
	if ephemeral {
		if err := ValidateASCIIVolumeAttributeKeys(context); err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "NodePublishVolume: %v", err)
		}
	}

	var err error
	context, err = ValidateVolumeAttributeKeys(context)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "NodePublishVolume: %v", err)
	}
	if err := d.validateInlineVolumeKeyVaultAccess(context); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "NodePublishVolume: %v", err)
	}

	serviceAccountTokens := getServiceAccountTokens(secrets, context)
	if context != nil {
		// token request
		if serviceAccountTokens != "" && useWorkloadIdentity(context) {
			if d.canSkipRepublishNodeStage(context, target) {
				klog.V(2).Infof("NodePublishVolume: volume(%s) already mounted on %s with clientID auth, skipping NodeStageVolume (no time-bound credential to refresh)", volumeID, target)
				return &csi.NodePublishVolumeResponse{}, nil
			}
			klog.V(2).Infof("NodePublishVolume: volume(%s) mount on %s with service account token, clientID: %s", volumeID, target, getValueInMap(context, clientIDField))
			_, err := d.NodeStageVolume(ctx, &csi.NodeStageVolumeRequest{
				StagingTargetPath: target,
				VolumeContext:     context,
				VolumeCapability:  volCap,
				VolumeId:          volumeID,
				Secrets:           secrets,
			})
			return &csi.NodePublishVolumeResponse{}, err
		}

		// ephemeral volume
		if ephemeral {
			setKeyValueInMap(context, secretNamespaceField, context[podNamespaceField])
			if !d.allowInlineVolumeKeyAccessWithIdentity && !useWorkloadIdentity(context) {
				// only get storage account from secret
				setKeyValueInMap(context, getAccountKeyFromSecretField, trueValue)
				setKeyValueInMap(context, storageAccountField, "")
				setKeyValueInMap(context, storageAccountNameField, "")
			}
			if d.canSkipRepublishNodeStage(context, target) {
				klog.V(2).Infof("NodePublishVolume: ephemeral volume(%s) already mounted on %s, skipping NodeStageVolume (no time-bound credential to refresh)", volumeID, target)
				return &csi.NodePublishVolumeResponse{}, nil
			}
			klog.V(6).Infof("NodePublishVolume: ephemeral volume(%s) mount on %s", volumeID, target)
			_, err := d.NodeStageVolume(ctx, &csi.NodeStageVolumeRequest{
				StagingTargetPath: target,
				VolumeContext:     context,
				VolumeCapability:  volCap,
				VolumeId:          volumeID,
			})
			return &csi.NodePublishVolumeResponse{}, err
		}

		if perm := getValueInMap(context, mountPermissionsField); perm != "" {
			var err error
			if mountPermissions, err = strconv.ParseUint(perm, 8, 32); err != nil {
				return nil, status.Errorf(codes.InvalidArgument, "invalid mountPermissions %s", perm)
			}
		}
	}

	source := req.GetStagingTargetPath()
	if len(source) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Staging target not provided")
	}

	mc := csiMetrics.NewCSIMetricContext("node_publish_volume")
	isOperationSucceeded := false
	defer func() {
		mc.Observe(isOperationSucceeded)
	}()

	mountOptions := []string{"bind"}
	if req.GetReadonly() {
		mountOptions = append(mountOptions, "ro")
	}

	// Pass shouldUnmount=false: NodePublishVolume must not unmount a stale mount to
	// prevent a race where the app container loses its volume mid-write.
	mnt, err := d.ensureMountPoint(target, fs.FileMode(mountPermissions), false, false)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Could not mount target %q: %v", target, err)
	}
	if mnt {
		klog.V(2).Infof("NodePublishVolume: volume %s is already mounted on %s", volumeID, target)
		isOperationSucceeded = true
		return &csi.NodePublishVolumeResponse{}, nil
	}

	klog.V(2).Infof("NodePublishVolume: volume %s mounting %s at %s with mountOptions: %v", volumeID, source, target, mountOptions)
	if d.enableBlobMockMount {
		klog.Warningf("NodePublishVolume: mock mount on volumeID(%s), this is only for TESTING!!!", volumeID)
		if err := volumehelper.MakeDir(target, os.FileMode(mountPermissions)); err != nil {
			klog.Errorf("MakeDir failed on target: %s (%v)", target, err)
			return nil, status.Errorf(codes.Internal, "%v", err)
		}
		return &csi.NodePublishVolumeResponse{}, nil
	}

	if err := d.mounter.Mount(source, target, "", mountOptions); err != nil {
		if removeErr := os.Remove(target); removeErr != nil {
			return nil, status.Errorf(codes.Internal, "Could not remove mount target %q: %v", target, removeErr)
		}
		return nil, status.Errorf(codes.Internal, "Could not mount %q at %q: %v", source, target, err)
	}
	klog.V(2).Infof("NodePublishVolume: volume %s mount %s at %s successfully", volumeID, source, target)

	isOperationSucceeded = true
	return &csi.NodePublishVolumeResponse{}, nil
}

func (d *Driver) mountBlobfuseWithProxy(ctx context.Context, args []string, protocol string, authEnv []string) (string, error) {
	mc := csiMetrics.NewCSIMetricContext("node_blobfuse_proxy_mount")
	isOperationSucceeded := false
	defer func() {
		mc.ObserveWithLabels(isOperationSucceeded, csiMetrics.Protocol, protocol)
	}()

	connectionTimeout := time.Duration(d.blobfuseProxyConnTimeout) * time.Second
	dialCtx, dialCancel := context.WithTimeout(ctx, connectionTimeout)
	defer dialCancel()
	klog.V(2).Infof("start connecting to blobfuse proxy, protocol: %s, args: %v", protocol, args)
	conn, err := grpc.DialContext(dialCtx, d.blobfuseProxyEndpoint, grpc.WithInsecure(), grpc.WithBlock())
	if err != nil {
		klog.Errorf("failed to connect to blobfuse proxy: %v", err)
		return "", err
	}
	defer func() {
		if err := conn.Close(); err != nil {
			klog.Errorf("failed to close connection to blobfuse proxy: %v", err)
		}
	}()

	mountClient := NewMountClient(conn)
	capabilityCtx, capabilityCancel := context.WithTimeout(ctx, connectionTimeout)
	capabilities, capabilityErr := mountClient.service.GetMountCapabilities(capabilityCtx, &mount_azure_blob.MountCapabilitiesRequest{})
	capabilityCancel()
	if capabilityErr != nil && status.Code(capabilityErr) != codes.Unimplemented {
		return "", fmt.Errorf("failed to get blobfuse proxy mount capabilities: %w", capabilityErr)
	}

	mountreq := mount_azure_blob.MountAzureBlobRequest{
		Protocol: protocol,
		AuthEnv:  authEnv,
	}
	argumentFormat := "structured argv"
	if capabilities.GetStructuredArgsSupported() {
		mountreq.Args = args
		if protocol == Fuse2 {
			mountreq.Args = append([]string{"mount"}, args...)
		}
	} else {
		// Old proxies also use strings.Fields when rewriting telemetry, so
		// reject all Unicode whitespace before falling back to string transport.
		for i, arg := range args {
			if arg == "" || strings.ContainsRune(arg, '\x00') || strings.IndexFunc(arg, unicode.IsSpace) >= 0 {
				return "", status.Errorf(codes.InvalidArgument, "legacy blobfuse proxy cannot preserve mount argument %d: empty values, NUL and whitespace are not supported", i)
			}
		}
		klog.Warning("blobfuse proxy does not support structured mount arguments; using the legacy string format")
		mountreq.MountArgs = strings.Join(args, " ")
		argumentFormat = "legacy string"
	}
	klog.V(2).Infof("begin to mount with blobfuse proxy, argument format: %s, protocol: %s, args: %v", argumentFormat, protocol, args)
	resp, err := mountClient.service.MountAzureBlob(ctx, &mountreq)
	if err != nil {
		klog.Error("GRPC call returned with an error:", err)
	}
	var output string
	if resp != nil {
		output = resp.GetOutput()
	}
	klog.V(2).Infof("mount with blobfuse proxy completed, protocol: %s, args: %v, output: %s, error: %v", protocol, args, output, err)

	isOperationSucceeded = err == nil
	return output, err
}

// isLegacyArgSpace matches the whitespace (regexp \s: space, \t, \n, \f, \r)
// that the legacy string transport collapsed and split on.
func isLegacyArgSpace(r rune) bool {
	return r == ' ' || r == '\t' || r == '\n' || r == '\f' || r == '\r'
}

func buildBlobfuseMountArgs(targetPath string, mountOptions []string) []string {
	args := []string{targetPath}
	// Tokenize each entry exactly as the legacy transport did, so existing
	// PV/StorageClass entries such as "-o allow_other -o ro" keep their meaning.
	for _, opt := range mountOptions {
		args = append(args, strings.FieldsFunc(opt, isLegacyArgSpace)...)
	}
	return args
}

func (d *Driver) isDistributedCacheSupported(ctx context.Context, protocol string) (bool, error) {
	if d.enableBlobfuseProxy {
		connectionTimeout := time.Duration(d.blobfuseProxyConnTimeout) * time.Second
		dialCtx, dialCancel := context.WithTimeout(ctx, connectionTimeout)
		defer dialCancel()

		conn, err := grpc.DialContext(dialCtx, d.blobfuseProxyEndpoint, grpc.WithInsecure(), grpc.WithBlock())
		if err != nil {
			return false, fmt.Errorf("failed to connect to blobfuse proxy: %w", err)
		}
		defer func() {
			if err := conn.Close(); err != nil {
				klog.Errorf("failed to close connection to blobfuse proxy: %v", err)
			}
		}()

		response, err := NewMountClient(conn).service.GetBlobfuseCapabilities(ctx, &mount_azure_blob.BlobfuseCapabilitiesRequest{
			Protocol: protocol,
		})
		if err != nil {
			return false, fmt.Errorf("failed to get blobfuse capabilities from proxy: %w", err)
		}
		return response.GetDistributedCacheSupported(), nil
	}
	if protocol != Fuse2 {
		return false, nil
	}

	cmd := exec.CommandContext(ctx, "blobfuse2", "mount", "--help")
	output, err := cmd.CombinedOutput()
	if err != nil {
		return false, fmt.Errorf("failed to inspect blobfuse2 mount capabilities: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return strings.Contains(string(output), distributedCacheDiscoveryFlag), nil
}

func logDistributedCacheUnavailable(volumeID string, probeErr error) {
	message := distributedCacheUnavailableMessage
	if probeErr != nil {
		message = fmt.Sprintf("BlobFuse2 distributed-cache support could not be verified: %v. Distributed-cache options were removed and local block cache was selected.", probeErr)
	}
	klog.Warningf("volume(%s): %s", volumeID, message)
}

func (d *Driver) mountBlobfuseInsideDriver(args string, protocol string, authEnv []string) (string, error) {
	mc := csiMetrics.NewCSIMetricContext("node_blobfuse_mount")
	isOperationSucceeded := false
	defer func() {
		mc.ObserveWithLabels(isOperationSucceeded, csiMetrics.Protocol, protocol)
	}()

	var cmd *exec.Cmd

	args = volumehelper.TrimDuplicatedSpace(args)

	mountLog := "mount inside driver with"
	if protocol == Fuse2 {
		mountLog += " v2"
		args = "mount " + args
		cmd = exec.Command("blobfuse2", strings.Split(args, " ")...)
	} else {
		mountLog += " v1"
		cmd = exec.Command("blobfuse", strings.Split(args, " ")...)
	}
	klog.V(2).Infof("%s, protocol: %s, args: %s", mountLog, protocol, args)

	cmd.Env = append(os.Environ(), authEnv...)
	output, err := cmd.CombinedOutput()
	klog.V(2).Infof("mount output: %s\n", string(output))

	isOperationSucceeded = err == nil
	return string(output), err
}

// NodeUnpublishVolume unmount the volume from the target path
func (d *Driver) NodeUnpublishVolume(_ context.Context, req *csi.NodeUnpublishVolumeRequest) (*csi.NodeUnpublishVolumeResponse, error) {
	volumeID := req.GetVolumeId()
	if len(volumeID) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Volume ID missing in request")
	}
	targetPath := req.GetTargetPath()
	if len(targetPath) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Target path missing in request")
	}

	mc := csiMetrics.NewCSIMetricContext("node_unpublish_volume")
	isOperationSucceeded := false
	defer func() {
		mc.Observe(isOperationSucceeded)
	}()

	klog.V(2).Infof("NodeUnpublishVolume: unmounting volume %s on %s", volumeID, targetPath)
	err := mount.CleanupMountPoint(targetPath, d.mounter, true /*extensiveMountPointCheck*/)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to unmount target %q: %v", targetPath, err)
	}
	klog.V(2).Infof("NodeUnpublishVolume: unmount volume %s on %s successfully", volumeID, targetPath)

	isOperationSucceeded = true
	return &csi.NodeUnpublishVolumeResponse{}, nil
}

// NodeStageVolume mount the volume to a staging path
func (d *Driver) NodeStageVolume(ctx context.Context, req *csi.NodeStageVolumeRequest) (*csi.NodeStageVolumeResponse, error) {
	volumeID := req.GetVolumeId()
	if len(volumeID) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Volume ID missing in request")
	}
	targetPath := req.GetStagingTargetPath()
	if len(targetPath) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Staging target not provided")
	}
	volumeCapability := req.GetVolumeCapability()
	if volumeCapability == nil {
		return nil, status.Error(codes.InvalidArgument, "Volume capability not provided")
	}

	lockKey := fmt.Sprintf("%s-%s", volumeID, targetPath)
	if acquired := d.volumeLocks.TryAcquire(lockKey); !acquired {
		return nil, status.Errorf(codes.Aborted, volumeOperationAlreadyExistsFmt, volumeID)
	}
	defer d.volumeLocks.Release(lockKey)

	mountFlags := req.GetVolumeCapability().GetMount().GetMountFlags()
	volumeMountGroup := req.GetVolumeCapability().GetMount().GetVolumeMountGroup()
	attrib := req.GetVolumeContext()

	// Inline volume attributes are attacker-controlled; reject non-ASCII keys
	// before any lookup or mutation so Unicode/case tricks can't bypass the
	// ephemeral-volume security guard in NodePublishVolume.
	if isEphemeralVolume(attrib) {
		if err := ValidateASCIIVolumeAttributeKeys(attrib); err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "NodeStageVolume: %v", err)
		}
	}

	var err error
	attrib, err = ValidateVolumeAttributeKeys(attrib)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "NodeStageVolume: %v", err)
	}
	if err := d.validateInlineVolumeKeyVaultAccess(attrib); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "NodeStageVolume: %v", err)
	}

	secrets := req.GetSecrets()
	serviceAccountTokens := getServiceAccountTokens(secrets, attrib)

	if useWorkloadIdentity(attrib) && serviceAccountTokens == "" {
		klog.V(2).Infof("Skip NodeStageVolume for volume(%s) since clientID %s is provided but service account token is empty", volumeID, getValueInMap(attrib, clientIDField))
		return &csi.NodeStageVolumeResponse{}, nil
	}

	// Kubernetes 1.35+ may deliver the service account token via Secrets
	// (CSIDriver.spec.serviceAccountTokenInSecrets) instead of VolumeContext.
	// GetAuthEnv reads serviceAccountTokenField from attrib only, so propagate
	// the resolved token into a copy of attrib without mutating the request map.
	if serviceAccountTokens != "" && getValueInMap(attrib, serviceAccountTokenField) == "" {
		attribWithServiceAccountToken := make(map[string]string, len(attrib)+1)
		for k, v := range attrib {
			attribWithServiceAccountToken[k] = v
		}
		attribWithServiceAccountToken[serviceAccountTokenField] = serviceAccountTokens
		attrib = attribWithServiceAccountToken
	}

	var serverAddress, storageEndpointSuffix, protocol, ephemeralVolMountOptions, blobStorageAccountType string
	var ephemeralVol, isHnsEnabled bool

	containerNameReplaceMap := map[string]string{}

	fsGroupChangePolicy := d.fsGroupChangePolicy

	mountPermissions := d.mountPermissions
	performChmodOp := (mountPermissions > 0)
	for k, v := range attrib {
		switch strings.ToLower(k) {
		case serverNameField:
			serverAddress = v
		case protocolField:
			protocol = v
		case storageEndpointSuffixField:
			storageEndpointSuffix = v
		case ephemeralField:
			ephemeralVol = strings.EqualFold(v, trueValue)
		case mountOptionsField:
			ephemeralVolMountOptions = v
		case isHnsEnabledField:
			isHnsEnabled = strings.EqualFold(v, trueValue)
		case pvcNamespaceKey:
			containerNameReplaceMap[pvcNamespaceMetadata] = v
		case pvcNameKey:
			containerNameReplaceMap[pvcNameMetadata] = v
		case pvNameKey:
			containerNameReplaceMap[pvNameMetadata] = v
		case mountPermissionsField:
			if v != "" {
				var err error
				var perm uint64
				if perm, err = strconv.ParseUint(v, 8, 32); err != nil {
					return nil, status.Errorf(codes.InvalidArgument, "invalid mountPermissions %s", v)
				}
				if perm == 0 {
					performChmodOp = false
				} else {
					mountPermissions = perm
				}
			}
		case fsGroupChangePolicyField:
			fsGroupChangePolicy = v
		case blobStorageAccountTypeField:
			blobStorageAccountType = v
		}
	}

	if !isSupportedFSGroupChangePolicy(fsGroupChangePolicy) {
		return nil, status.Errorf(codes.InvalidArgument, "fsGroupChangePolicy(%s) is not supported, supported fsGroupChangePolicy list: %v", fsGroupChangePolicy, supportedFSGroupChangePolicyList)
	}

	// For ephemeral inline volumes the user controls volumeAttributes; an empty
	// containerName would cause appendDefaultMountOptions to emit a bare
	// "--container-name" flag, which shifts blobfuse2's argv and disables
	// driver-controlled flags. Fail fast before any I/O.
	if ephemeralVol && getValueInMap(attrib, containerNameField) == "" {
		return nil, status.Errorf(codes.InvalidArgument, "NodeStageVolume: containerName must be specified for ephemeral volumes")
	}

	// Inline volume attributes are user-controlled, so the server and endpoint
	// suffix are validated for every inline volume regardless of auth type.
	trustedStorageEndpointSuffix := d.getStorageEndPointSuffix()
	if ephemeralVol {
		if strings.TrimSpace(storageEndpointSuffix) != "" &&
			!strings.EqualFold(strings.Trim(storageEndpointSuffix, "."), strings.Trim(trustedStorageEndpointSuffix, ".")) {
			return nil, status.Errorf(codes.InvalidArgument,
				"NodeStageVolume: storageEndpointSuffix must match the configured Azure cloud for ephemeral volumes")
		}
		storageEndpointSuffix = trustedStorageEndpointSuffix
	}

	mc := csiMetrics.NewCSIMetricContext("node_stage_volume").WithBasicVolumeInfo(d.cloud.ResourceGroup, "", d.Name)
	isOperationSucceeded := false
	defer func() {
		mc.WithAdditionalVolumeInfo(VolumeID, volumeID).ObserveWithLabels(isOperationSucceeded,
			csiMetrics.Protocol, protocol,
			csiMetrics.StorageAccountType, blobStorageAccountType,
			csiMetrics.IsHnsEnabled, strconv.FormatBool(isHnsEnabled))
	}()
	mnt, err := d.ensureMountPoint(targetPath, fs.FileMode(mountPermissions), true, ephemeralVol)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Could not mount target %q: %v", targetPath, err)
	}

	_, accountName, _, containerName, authEnv, err := d.GetAuthEnv(ctx, volumeID, protocol, attrib, secrets)
	if err != nil && !mnt {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}

	if mnt {
		klog.V(2).Infof("NodeStageVolume: volume %s is already mounted on %s", volumeID, targetPath)
		isOperationSucceeded = true
		return &csi.NodeStageVolumeResponse{}, nil
	}

	// replace pv/pvc name namespace metadata in subDir
	containerName = replaceWithMap(containerName, containerNameReplaceMap)

	// Inline volume attributes are user-controlled; validate containerName
	// before it is appended to the blobfuse2 args string.
	if ephemeralVol {
		if err := ValidateContainerName(containerName); err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "NodeStageVolume: %v", err)
		}
		if err := validateInlineStorageAccountName(accountName); err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "NodeStageVolume: %v", err)
		}
	}

	if strings.TrimSpace(storageEndpointSuffix) == "" {
		storageEndpointSuffix = trustedStorageEndpointSuffix
	}

	if strings.TrimSpace(serverAddress) == "" {
		// server address is "accountname.blob.core.windows.net" by default
		serverAddress = fmt.Sprintf("%s.blob.%s", accountName, storageEndpointSuffix)
	}
	if ephemeralVol {
		originalServerAddress := serverAddress
		serverAddress, err = normalizeInlineVolumeServer(originalServerAddress, accountName, trustedStorageEndpointSuffix)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "NodeStageVolume: %v", err)
		}
	}

	if isReadOnlyFromCapability(volumeCapability) {
		if isNFSProtocol(protocol) {
			mountFlags = util.JoinMountOptions(mountFlags, []string{"ro"})
		} else {
			mountFlags = util.JoinMountOptions(mountFlags, []string{"-o ro"})
		}
		klog.V(2).Infof("CSI volume is read-only, mounting with extra option ro")
	}

	if isNFSProtocol(protocol) {
		klog.V(2).Infof("target %v\nprotocol %v\n\nvolumeId %v\nmountflags %v\nserverAddress %v",
			targetPath, protocol, volumeID, mountFlags, serverAddress)

		mountType := AZNFS
		if !d.enableAznfsMount || protocol == NFSv3 {
			mountType = NFS
		}

		if storageEndpointSuffix != "" && mountType == AZNFS {
			aznfsEndpoint := strings.Replace(storageEndpointSuffix, "core.", "", 1)
			klog.V(2).Infof("set AZURE_ENDPOINT_OVERRIDE to %s", aznfsEndpoint)
			os.Setenv("AZURE_ENDPOINT_OVERRIDE", aznfsEndpoint)
		}

		source := fmt.Sprintf("%s:/%s/%s", serverAddress, accountName, containerName)
		mountOptions := util.JoinMountOptions(mountFlags, []string{"sec=sys,vers=3,nolock"})
		execFunc := func() error { return d.mounter.MountSensitive(source, targetPath, mountType, mountOptions, []string{}) }
		timeoutFunc := func() error { return fmt.Errorf("time out") }
		if err := volumehelper.WaitUntilTimeout(90*time.Second, execFunc, timeoutFunc); err != nil {
			var helpLinkMsg string
			if d.appendMountErrorHelpLink {
				helpLinkMsg = "\nPlease refer to http://aka.ms/blobmounterror for possible causes and solutions for mount errors."
			}
			return nil, status.Error(codes.Internal, fmt.Sprintf("volume(%s) mount %q on %q failed with %v%s", volumeID, source, targetPath, err, helpLinkMsg))
		}

		if performChmodOp {
			if !isReadOnlyFromCapability(volumeCapability) {
				if err := chmodIfPermissionMismatch(targetPath, os.FileMode(mountPermissions)); err != nil {
					return nil, status.Error(codes.Internal, err.Error())
				}
			} else {
				klog.V(2).Infof("skip chmod on targetPath(%s) since it's a read-only mount", targetPath)
			}
		} else {
			klog.V(2).Infof("skip chmod on targetPath(%s) since mountPermissions is set as 0", targetPath)
		}

		if volumeMountGroup != "" && fsGroupChangePolicy != FSGroupChangeNone {
			klog.V(2).Infof("set gid of volume(%s) as %s using fsGroupChangePolicy(%s)", volumeID, volumeMountGroup, fsGroupChangePolicy)
			start := time.Now()
			done := make(chan struct{})
			go func() {
				ticker := time.NewTicker(30 * time.Second)
				defer ticker.Stop()
				for {
					select {
					case <-done:
						return
					case <-ticker.C:
						select {
						case <-done:
							return
						default:
						}
						klog.V(2).Infof("SetVolumeOwnership for volume(%s) on %s is still running (elapsed: %v)", volumeID, targetPath, time.Since(start).Round(time.Second))
					}
				}
			}()
			err := volumehelper.SetVolumeOwnership(targetPath, volumeMountGroup, fsGroupChangePolicy)
			close(done)
			if err != nil {
				return nil, status.Error(codes.Internal, fmt.Sprintf("SetVolumeOwnership with volume(%s) on %s failed with %v", volumeID, targetPath, err))
			}
			klog.V(2).Infof("SetVolumeOwnership for volume(%s) on %s completed successfully (elapsed: %v)", volumeID, targetPath, time.Since(start).Round(time.Second))
		}

		isOperationSucceeded = true
		klog.V(2).Infof("volume(%s) mount %s on %s succeeded", volumeID, source, targetPath)
		return &csi.NodeStageVolumeResponse{}, nil
	}

	// Get mountOptions that the volume will be formatted and mounted with
	mountOptions := mountFlags
	if ephemeralVol {
		// Reject any user-supplied mount options that are security-sensitive and
		// must be driver-controlled (e.g. --tmp-path). Return InvalidArgument so
		// the caller knows their requested behaviour was not applied.
		sanitized, err := SanitizeMountOptions(tokenizeMountOptionsString(ephemeralVolMountOptions))
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "%v", err)
		}
		mountOptions = util.JoinMountOptions(mountOptions, sanitized)

		// Validate that no sanitized ephemeral mount option value contains
		// whitespace. Only applied to inline volumes because mountOptions for
		// PV/SC-backed volumes come from trusted cluster-admin configuration and
		// should not be broken by this check.
		if err := ValidateMountArgValues(sanitized); err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "NodeStageVolume: %v", err)
		}
	}
	if isHnsEnabled {
		mountOptions = util.JoinMountOptions(mountOptions, []string{"--use-adls=true"})
	}

	if !checkGidPresentInMountFlags(mountFlags) && volumeMountGroup != "" {

		// Validate as an unsigned integer (the POSIX GID type) before formatting it into
		// the args string. This is a defence-in-depth check; do not rely on apiserver
		// admission for a CSI-layer invariant.
		if _, err := strconv.ParseUint(volumeMountGroup, 10, 32); err != nil {
			return nil, status.Errorf(codes.InvalidArgument,
				"invalid volumeMountGroup %q: must be an unsigned 32-bit integer (POSIX GID)", volumeMountGroup)
		}
		klog.V(2).Infof("append volumeMountGroup %s", volumeMountGroup)
		mountOptions = append(mountOptions, fmt.Sprintf("-o gid=%s", volumeMountGroup))
	}

	if hasDistributedCacheMountOptions(mountOptions) {
		distributedCacheSupported, probeErr := d.isDistributedCacheSupported(ctx, protocol)
		if probeErr != nil || !distributedCacheSupported {
			mountOptions = fallbackToLocalBlockCache(mountOptions)
			logDistributedCacheUnavailable(volumeID, probeErr)
		}
	}

	tmpPath := fmt.Sprintf("%s/%s", "/mnt", volumeID)
	if d.appendTimeStampInCacheDir {
		tmpPath += fmt.Sprintf("#%d", time.Now().Unix())
	}
	mountOptions = appendDefaultMountOptions(mountOptions, tmpPath, containerName)

	args := targetPath
	for _, opt := range mountOptions {
		args = args + " " + opt
	}

	klog.V(2).Infof("target %v protocol %v volumeId %v\nmountflags %v\nmountOptions %v volumeMountGroup %s\nargs %v\nserverAddress %v",
		targetPath, protocol, volumeID, mountFlags, mountOptions, volumeMountGroup, args, serverAddress)

	authEnv = append(authEnv, "AZURE_STORAGE_ACCOUNT="+accountName, "AZURE_STORAGE_BLOB_ENDPOINT="+serverAddress)
	if blobStorageAccountType != "" {
		klog.V(2).Infof("set AZURE_STORAGE_ACCOUNT_TYPE to %s", blobStorageAccountType)
		authEnv = append(authEnv, "AZURE_STORAGE_ACCOUNT_TYPE="+blobStorageAccountType)
	}
	if d.enableBlobMockMount {
		klog.Warningf("NodeStageVolume: mock mount on volumeID(%s), this is only for TESTING!!!", volumeID)
		if err := volumehelper.MakeDir(targetPath, os.FileMode(mountPermissions)); err != nil {
			klog.Errorf("MakeDir failed on target: %s (%v)", targetPath, err)
			return nil, status.Errorf(codes.Internal, "%v", err)
		}
		return &csi.NodeStageVolumeResponse{}, nil
	}

	var output string
	if d.enableBlobfuseProxy {
		output, err = d.mountBlobfuseWithProxy(ctx, buildBlobfuseMountArgs(targetPath, mountOptions), protocol, authEnv)
	} else {
		output, err = d.mountBlobfuseInsideDriver(args, protocol, authEnv)
	}

	if err != nil {
		var helpLinkMsg string
		if d.appendMountErrorHelpLink {
			helpLinkMsg = "\nPlease refer to http://aka.ms/blobmounterror for possible causes and solutions for mount errors."
		}
		err = status.Errorf(codes.Internal, "Mount failed with error: %v, output: %v%s", err, output, helpLinkMsg)
		klog.Errorf("%v", err)
		notMnt, mntErr := d.mounter.IsLikelyNotMountPoint(targetPath)
		if mntErr != nil {
			klog.Errorf("IsLikelyNotMountPoint check failed: %v", mntErr)
			return nil, err
		}
		if !notMnt {
			if mntErr = d.mounter.Unmount(targetPath); mntErr != nil {
				klog.Errorf("Failed to unmount: %v", mntErr)
				return nil, err
			}
			notMnt, mntErr := d.mounter.IsLikelyNotMountPoint(targetPath)
			if mntErr != nil {
				klog.Errorf("IsLikelyNotMountPoint check failed: %v", mntErr)
				return nil, err
			}
			if !notMnt {
				// This is very odd, we don't expect it.  We'll try again next sync loop.
				klog.Errorf("%s is still mounted, despite call to unmount().  Will try again next sync loop.", targetPath)
				return nil, err
			}
		}
		os.Remove(targetPath)
		return nil, err
	}

	// wait a few seconds to make sure blobfuse mount is successful
	// please refer to https://github.com/Azure/azure-storage-fuse/pull/1088 for more details
	if err := waitForMount(targetPath, waitForMountInterval, waitForMountTimeout); err != nil {
		return nil, fmt.Errorf("failed to wait for mount: %w", err)
	}

	klog.V(2).Infof("volume(%s) mount on %q succeeded", volumeID, targetPath)
	isOperationSucceeded = true
	return &csi.NodeStageVolumeResponse{}, nil
}

// NodeUnstageVolume unmount the volume from the staging path
func (d *Driver) NodeUnstageVolume(_ context.Context, req *csi.NodeUnstageVolumeRequest) (*csi.NodeUnstageVolumeResponse, error) {
	volumeID := req.GetVolumeId()
	if len(volumeID) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Volume ID not provided")
	}

	stagingTargetPath := req.GetStagingTargetPath()
	if len(stagingTargetPath) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Staging target not provided")
	}

	lockKey := fmt.Sprintf("%s-%s", volumeID, stagingTargetPath)
	if acquired := d.volumeLocks.TryAcquire(lockKey); !acquired {
		return nil, status.Errorf(codes.Aborted, volumeOperationAlreadyExistsFmt, volumeID)
	}
	defer d.volumeLocks.Release(lockKey)

	mc := csiMetrics.NewCSIMetricContext("node_unstage_volume").WithBasicVolumeInfo(d.cloud.ResourceGroup, "", d.Name)
	isOperationSucceeded := false
	defer func() {
		mc.WithAdditionalVolumeInfo(VolumeID, volumeID).Observe(isOperationSucceeded)
	}()

	klog.V(2).Infof("NodeUnstageVolume: volume %s unmounting on %s", volumeID, stagingTargetPath)
	err := mount.CleanupMountPoint(stagingTargetPath, d.mounter, true /*extensiveMountPointCheck*/)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to unmount staging target %q: %v", stagingTargetPath, err)
	}
	klog.V(2).Infof("NodeUnstageVolume: volume %s unmount on %s successfully", volumeID, stagingTargetPath)

	isOperationSucceeded = true
	return &csi.NodeUnstageVolumeResponse{}, nil
}

// NodeGetCapabilities return the capabilities of the Node plugin
func (d *Driver) NodeGetCapabilities(_ context.Context, _ *csi.NodeGetCapabilitiesRequest) (*csi.NodeGetCapabilitiesResponse, error) {
	return &csi.NodeGetCapabilitiesResponse{
		Capabilities: d.NSCap,
	}, nil
}

// NodeGetInfo return info of the node on which this plugin is running
func (d *Driver) NodeGetInfo(_ context.Context, _ *csi.NodeGetInfoRequest) (*csi.NodeGetInfoResponse, error) {
	mc := csiMetrics.NewCSIMetricContext("node_get_info")
	defer mc.Observe(true)

	return &csi.NodeGetInfoResponse{
		NodeId: d.NodeID,
	}, nil
}

// NodeExpandVolume node expand volume
func (d *Driver) NodeExpandVolume(_ context.Context, _ *csi.NodeExpandVolumeRequest) (*csi.NodeExpandVolumeResponse, error) {
	return nil, status.Error(codes.Unimplemented, "NodeExpandVolume is not yet implemented")
}

// NodeGetVolumeStats get volume stats
func (d *Driver) NodeGetVolumeStats(ctx context.Context, req *csi.NodeGetVolumeStatsRequest) (*csi.NodeGetVolumeStatsResponse, error) {
	if len(req.VolumeId) == 0 {
		return nil, status.Error(codes.InvalidArgument, "NodeGetVolumeStats volume ID was empty")
	}
	if len(req.VolumePath) == 0 {
		return nil, status.Error(codes.InvalidArgument, "NodeGetVolumeStats volume path was empty")
	}

	// check if the volume stats is cached
	cache, err := d.volStatsCache.Get(ctx, req.VolumeId, azcache.CacheReadTypeDefault)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}
	if cache != nil {
		resp := cache.(*csi.NodeGetVolumeStatsResponse)
		klog.V(6).Infof("NodeGetVolumeStats: volume stats for volume %s path %s is cached", req.VolumeId, req.VolumePath)
		return resp, nil
	}

	mc := csiMetrics.NewCSIMetricContext("node_get_volume_stats").WithBasicVolumeInfo(d.cloud.ResourceGroup, "", d.Name)
	isOperationSucceeded := false
	defer func() {
		mc.WithAdditionalVolumeInfo(VolumeID, req.VolumeId).Observe(isOperationSucceeded)
	}()

	if _, err := os.Lstat(req.VolumePath); err != nil {
		if os.IsNotExist(err) {
			return nil, status.Errorf(codes.NotFound, "path %s does not exist", req.VolumePath)
		}
		return nil, status.Errorf(codes.Internal, "failed to stat file %s: %v", req.VolumePath, err)
	}

	klog.V(6).Infof("NodeGetVolumeStats: begin to get VolumeStats on volume %s path %s", req.VolumeId, req.VolumePath)

	volumeMetrics, err := volume.NewMetricsStatFS(req.VolumePath).GetMetrics()
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to get metrics: %v", err)
	}

	available, ok := volumeMetrics.Available.AsInt64()
	if !ok {
		return nil, status.Errorf(codes.Internal, "failed to transform volume available size(%v)", volumeMetrics.Available)
	}
	capacity, ok := volumeMetrics.Capacity.AsInt64()
	if !ok {
		return nil, status.Errorf(codes.Internal, "failed to transform volume capacity size(%v)", volumeMetrics.Capacity)
	}
	used, ok := volumeMetrics.Used.AsInt64()
	if !ok {
		return nil, status.Errorf(codes.Internal, "failed to transform volume used size(%v)", volumeMetrics.Used)
	}

	inodesFree, ok := volumeMetrics.InodesFree.AsInt64()
	if !ok {
		return nil, status.Errorf(codes.Internal, "failed to transform disk inodes free(%v)", volumeMetrics.InodesFree)
	}
	inodes, ok := volumeMetrics.Inodes.AsInt64()
	if !ok {
		return nil, status.Errorf(codes.Internal, "failed to transform disk inodes(%v)", volumeMetrics.Inodes)
	}
	inodesUsed, ok := volumeMetrics.InodesUsed.AsInt64()
	if !ok {
		return nil, status.Errorf(codes.Internal, "failed to transform disk inodes used(%v)", volumeMetrics.InodesUsed)
	}

	resp := &csi.NodeGetVolumeStatsResponse{
		Usage: []*csi.VolumeUsage{
			{
				Unit:      csi.VolumeUsage_BYTES,
				Available: available,
				Total:     capacity,
				Used:      used,
			},
			{
				Unit:      csi.VolumeUsage_INODES,
				Available: inodesFree,
				Total:     inodes,
				Used:      inodesUsed,
			},
		},
	}

	isOperationSucceeded = true
	klog.V(6).Infof("NodeGetVolumeStats: volume stats for volume %s path %s is %v", req.VolumeId, req.VolumePath, resp)
	// cache the volume stats per volume
	d.volStatsCache.Set(req.VolumeId, resp)
	return resp, nil
}

// ensureMountPoint: create mount point if not exists.
//
// Uses a lightweight kernel-level probe (probeMount) to detect stale mounts.
// On Linux this calls syscall.Statfs, which is served entirely by the kernel
// FUSE layer without issuing any data-plane request to Azure Blob Storage.
// On Windows it uses os.Lstat. Both detect the failure modes that matter:
// ENOTCONN (blobfuse died), ESTALE, EIO.
//
// When shouldUnmount is true (NodeStageVolume path), a failed probe triggers
// an unmount so the mount can be recreated by the caller.
//
// When shouldUnmount is false (NodePublishVolume republish path), a failed
// probe returns the error without unmounting to avoid a data-loss race.
//
// Returns:
//   - (true, nil) if the target is already a healthy mount point
//   - (true, err) if the target is mounted but the health check failed (shouldUnmount=false)
//   - (false, nil) if the target was freshly created or successfully unmounted
//   - (false, err) on other failures
//
// ephemeralVol indicates whether this call is on the CSI ephemeral (inline)
// volume mount path; kubelet reconciles those on every sync loop, so the
// "already mounted" log is demoted to V(6) to avoid log flooding.
func (d *Driver) ensureMountPoint(target string, perm os.FileMode, shouldUnmount, ephemeralVol bool) (bool, error) {
	notMnt, err := d.mounter.IsLikelyNotMountPoint(target)
	if err != nil && !os.IsNotExist(err) {
		if IsCorruptedDir(target) {
			notMnt = false
			klog.Warningf("detected corrupted mount for targetPath [%s]", target)
		} else {
			return !notMnt, err
		}
	}

	// Check all the mountpoints in case IsLikelyNotMountPoint
	// cannot handle --bind mount
	mountList, err := d.mounter.List()
	if err != nil {
		return !notMnt, err
	}

	targetAbs, err := filepath.Abs(target)
	if err != nil {
		return !notMnt, err
	}

	for _, mountPoint := range mountList {
		if mountPoint.Path == targetAbs {
			notMnt = false
			break
		}
	}

	if !notMnt {
		// For NodePublishVolume (shouldUnmount=false), skip the data-plane
		// health probe: the mount table entry is authoritative for the bind
		// mount, and kubelet republishes every ~1min due to
		// CSIDriver.spec.requiresRepublish=true. A per-republish probe would
		// be wasteful even though probeMount is cheap.
		if !shouldUnmount {
			if ephemeralVol {
				klog.V(6).Infof("already mounted to target %s", target)
			} else {
				klog.V(2).Infof("already mounted to target %s", target)
			}
			return !notMnt, nil
		}

		// testing original mount point, make sure the mount link is valid.
		// Use a cheap kernel-level probe (probeMount) instead of ReadDir(1):
		// on Linux this calls syscall.Statfs which is served entirely by the
		// kernel FUSE layer, so it does not issue any data-plane request to
		// Azure Blob Storage. ReadDir would translate into a BlockBlob.List()
		// (ListBlobs) REST call which is expensive on large containers and
		// adds unnecessary load on every mount health probe. The Statfs-based
		// check still detects the failure modes we care about (ENOTCONN when
		// the blobfuse process died, ESTALE, EIO on a broken mount).
		err := probeMount(target)
		if err == nil {
			if ephemeralVol {
				klog.V(6).Infof("already mounted to target %s", target)
			} else {
				klog.V(2).Infof("already mounted to target %s", target)
			}
			return !notMnt, nil
		}
		if shouldUnmount {
			// mount link is invalid, now unmount and remount later
			klog.Warningf("probeMount %s failed with %v, unmounting stale mount to fix it", target, err)
			if err := d.mounter.Unmount(target); err != nil {
				klog.Errorf("Unmount directory %s failed with %v", target, err)
				return !notMnt, err
			}
			notMnt = true
			return !notMnt, err
		}
		// shouldUnmount is false: skip unmount to avoid data-loss race, but return
		// the error so kubelet can surface the failure and retry.
		klog.Warningf("probeMount %s failed with %v, skipping unmount (shouldUnmount=false)", target, err)
		return !notMnt, err
	}
	if err := volumehelper.MakeDir(target, perm); err != nil {
		klog.Errorf("MakeDir failed on target: %s (%v)", target, err)
		return !notMnt, err
	}
	return !notMnt, nil
}

func waitForMount(path string, intervel, timeout time.Duration) error {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	ticker := time.NewTicker(intervel)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			notMount, err := mount.New("").IsLikelyNotMountPoint(path)
			if err != nil {
				return err
			}
			if !notMount {
				klog.V(2).Infof("blobfuse mount at %s success", path)
				return nil
			}
		case <-timer.C:
			return fmt.Errorf("timeout waiting for mount %s", path)
		}
	}
}

func checkGidPresentInMountFlags(mountFlags []string) bool {
	for _, mountFlag := range mountFlags {
		if strings.Contains(mountFlag, "gid=") {
			return true
		}
	}
	return false
}

// useWorkloadIdentity checks whether workload identity is used based on the presence of clientID or mountWithWIToken in volume attributes
func useWorkloadIdentity(attrib map[string]string) bool {
	if getValueInMap(attrib, clientIDField) != "" || getValueInMap(attrib, mountWithWITokenField) == trueValue {
		return true
	}
	return false
}

// getServiceAccountTokens retrieves service account tokens from the CSI request.
// It first checks the secrets map (new behavior when driver opts in to
// serviceAccountTokenInSecrets in Kubernetes 1.35+), then falls back to checking
// volumeContext for backward compatibility.
func getServiceAccountTokens(secrets, volumeContext map[string]string) string {
	// Check secrets field first (new behavior when driver opts in)
	if tokens, ok := secrets[serviceAccountTokenField]; ok {
		return tokens
	}
	// Fallback to volume context for backward compatibility
	return getValueInMap(volumeContext, serviceAccountTokenField)
}

// canSkipRepublishNodeStage reports whether a NodePublishVolume call is a kubelet
// requiresRepublish retry (target already mounted) whose auth mode has no time-bound
// credential to refresh. When true, callers should return success without re-invoking
// NodeStageVolume, avoiding wasteful ARM API calls (GetAccountInfo/ListKeys for
// clientID-only mounts). Although NodeStageVolume would eventually return early
// when it sees the mount is already present (mnt==true after ensureMountPoint),
// it still performs GetAuthEnv and other setup work before that check — skipping
// the call entirely avoids that overhead.
// The mountWithWIToken path is excluded so credential rotation continues on every
// republish.
//
// A lightweight os.Lstat is used to detect stale/broken mounts (ENOTCONN, ESTALE)
// so we don't mask failures by returning success on a dead mount.
func (d *Driver) canSkipRepublishNodeStage(volumeContext map[string]string, target string) bool {
	if strings.EqualFold(getValueInMap(volumeContext, mountWithWITokenField), trueValue) {
		return false
	}
	notMnt, err := d.mounter.IsLikelyNotMountPoint(target)
	if err != nil || notMnt {
		return false
	}
	// Verify the mount is healthy: os.Lstat is served by the kernel VFS
	// and returns ENOTCONN/ESTALE when the FUSE process died or the mount
	// is broken, without issuing any data-plane request.
	if _, err := os.Lstat(target); err != nil {
		return false
	}
	return true
}
