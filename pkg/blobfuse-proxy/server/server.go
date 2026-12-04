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
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"

	grpcprom "github.com/grpc-ecosystem/go-grpc-middleware/providers/prometheus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/klog/v2"
	"sigs.k8s.io/blob-csi-driver/pkg/blob"
	mount_azure_blob "sigs.k8s.io/blob-csi-driver/pkg/blobfuse-proxy/pb"
	"sigs.k8s.io/blob-csi-driver/pkg/util"
)

var (
	driverVersion string
)

// telemetryTagPrefix is used to identify the mounts done via blobcsi driver
const telemetryTagPrefix = "blobpartner-csi/"

const distributedCacheDiscoveryFlag = "--distributed-cache-discovery-endpoint"

type BlobfuseVersion int

const (
	BlobfuseV1 BlobfuseVersion = iota
	BlobfuseV2
)

func (v BlobfuseVersion) String() string {
	switch v {
	case BlobfuseV1:
		return "v1"
	case BlobfuseV2:
		return "v2"
	default:
		return fmt.Sprintf("unknown(%d)", int(v))
	}
}

type MountServer struct {
	blobfuseVersion BlobfuseVersion
	mount_azure_blob.UnimplementedMountServiceServer
	exec func(name string, arg ...string) *exec.Cmd
}

// NewMountServer returns a new Mountserver
func NewMountServiceServer() *MountServer {
	mountServer := &MountServer{}
	mountServer.blobfuseVersion = getBlobfuseVersion()
	mountServer.exec = exec.Command
	return mountServer
}

// MountAzureBlob mounts an azure blob container to given location
func (server *MountServer) MountAzureBlob(_ context.Context,
	req *mount_azure_blob.MountAzureBlobRequest,
) (resp *mount_azure_blob.MountAzureBlobResponse, err error) {
	if len(req.GetArgs()) > 0 && req.GetMountArgs() != "" {
		return nil, status.Error(codes.InvalidArgument, "specify either args or legacy mountArgs, not both")
	}
	args := append([]string(nil), req.GetArgs()...)
	if len(args) == 0 && req.GetMountArgs() != "" {
		klog.V(2).Info("received legacy string mount arguments")
		args = strings.Split(util.TrimDuplicatedSpace(req.GetMountArgs()), " ")
	}
	if len(args) == 0 || args[0] == "" {
		return nil, status.Error(codes.InvalidArgument, "mount arguments must include a non-empty target")
	}
	for _, arg := range args {
		if strings.ContainsRune(arg, '\x00') {
			return nil, status.Error(codes.InvalidArgument, "mount arguments must not contain NUL")
		}
	}
	authEnv := req.GetAuthEnv()
	protocol := req.GetProtocol()
	klog.V(2).Infof("received mount request: protocol: %s, server default blobfuseVersion: %s, mount args %v \n", protocol, server.blobfuseVersion, args)

	var cmd *exec.Cmd
	var result mount_azure_blob.MountAzureBlobResponse
	if protocol == blob.Fuse2 || server.blobfuseVersion == BlobfuseV2 {
		useV2Reason := "server default"
		if protocol == blob.Fuse2 {
			useV2Reason = fmt.Sprintf("protocol=%s", protocol)
		}
		if args[0] != "mount" {
			args = append([]string{"mount"}, args...)
		}
		// add this arg for blobfuse2 to solve the issue:
		// https://github.com/Azure/azure-storage-fuse/issues/1015
		if !hasMountFlag(args, "--ignore-open-flags") {
			klog.V(2).Infof("append --ignore-open-flags=true to mount args")
			args = append(args, "--ignore-open-flags=true")
		}
		if !hasMountFlag(args, "--disable-version-check") {
			klog.V(2).Infof("append --disable-version-check to mount args")
			args = append(args, "--disable-version-check=true")
		}
		// Adding telemetry tag to know that blob is been mounted through AKS CSI Driver
		args = addTelemetryTagToArgs(args)
		klog.V(2).Infof("mount with blobfuse2 (reason: %s), args: %v", useV2Reason, args)
		cmd = server.exec("blobfuse2", args...)
	} else {
		klog.V(2).Infof("mount with blobfuse (v1), args: %v", args)
		cmd = server.exec("blobfuse", args...)
	}

	cmd.Env = append(os.Environ(), authEnv...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		klog.Error("blobfuse mount failed: with error:", err.Error())
	} else {
		klog.V(2).Infof("successfully mounted")
	}
	result.Output = string(output)
	klog.V(2).Infof("blobfuse output: %s\n", result.Output)
	if err != nil {
		if strings.Contains(err.Error(), "executable file not found") {
			return &result, fmt.Errorf("%w, PATH=%s, %s", err, os.Getenv("PATH"), result.Output)
		}
		return &result, fmt.Errorf("%w %s", err, result.Output)
	}
	return &result, nil
}

// GetMountCapabilities is independent of the installed BlobFuse binary.
func (server *MountServer) GetMountCapabilities(_ context.Context,
	_ *mount_azure_blob.MountCapabilitiesRequest,
) (*mount_azure_blob.MountCapabilitiesResponse, error) {
	return &mount_azure_blob.MountCapabilitiesResponse{StructuredArgsSupported: true}, nil
}

// GetBlobfuseCapabilities reports capabilities exposed by the BlobFuse2 binary
// installed on the host.
func (server *MountServer) GetBlobfuseCapabilities(_ context.Context,
	req *mount_azure_blob.BlobfuseCapabilitiesRequest,
) (*mount_azure_blob.BlobfuseCapabilitiesResponse, error) {
	if req.GetProtocol() != blob.Fuse2 && server.blobfuseVersion != BlobfuseV2 {
		return &mount_azure_blob.BlobfuseCapabilitiesResponse{}, nil
	}

	cmd := server.exec("blobfuse2", "mount", "--help")
	output, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("failed to inspect blobfuse2 mount capabilities: %w: %s", err, strings.TrimSpace(string(output)))
	}

	return &mount_azure_blob.BlobfuseCapabilitiesResponse{
		DistributedCacheSupported: strings.Contains(string(output), distributedCacheDiscoveryFlag),
	}, nil
}

func RunGRPCServer(
	mountServer mount_azure_blob.MountServiceServer,
	enableTLS bool,
	listener net.Listener,
) error {
	serverOptions := []grpc.ServerOption{
		grpc.ChainUnaryInterceptor(
			grpcprom.NewServerMetrics().UnaryServerInterceptor(),
		),
	}

	grpcServer := grpc.NewServer(serverOptions...)

	mount_azure_blob.RegisterMountServiceServer(grpcServer, mountServer)

	klog.V(2).Infof("Start GRPC server at %s, TLS = %t", listener.Addr().String(), enableTLS)
	return grpcServer.Serve(listener)
}

func getBlobfuseVersion() BlobfuseVersion {
	osinfo, err := util.GetOSInfo("/etc/os-release")
	if err != nil {
		klog.Warningf("failed to get OS info: %v, default using blobfuse v1", err)
		return BlobfuseV1
	}

	if strings.EqualFold(osinfo.Distro, "azurelinux") && strings.EqualFold(osinfo.Variant, "azurecontainerlinux") {
		klog.V(2).Info("proxy default using blobfuse V2 for mounting on Azure Container Linux")
		return BlobfuseV2
	}

	if (strings.EqualFold(osinfo.Distro, "mariner") || strings.EqualFold(osinfo.Distro, "azurelinux")) && osinfo.Version >= "2.0" {
		klog.V(2).Info("proxy default using blobfuse V2 for mounting on azurelinux(mariner) 2.0+")
		return BlobfuseV2
	}

	if strings.EqualFold(osinfo.Distro, "rhcos") || strings.EqualFold(osinfo.Distro, "rhel") {
		klog.V(2).Info("proxy default using blobfuse V2 for mounting on RHCOS/RHEL")
		return BlobfuseV2
	}

	if strings.EqualFold(osinfo.Distro, "ubuntu") && osinfo.Version >= "22.04" {
		klog.V(2).Info("proxy default using blobfuse V2 for mounting on Ubuntu 22.04+")
		return BlobfuseV2
	}

	if strings.EqualFold(osinfo.Distro, "flatcar") {
		klog.V(2).Info("proxy default using blobfuse V2 for mounting on Flatcar Container Linux")
		return BlobfuseV2
	}

	klog.V(2).Info("proxy default using blobfuse V1 for mounting")
	return BlobfuseV1
}

func hasMountFlag(args []string, flag string) bool {
	for _, arg := range args {
		if arg == flag || strings.HasPrefix(arg, flag+"=") {
			return true
		}
	}
	return false
}

// Add the CSI tag without splitting or joining user-provided values.
func addTelemetryTagToArgs(args []string) []string {
	telemetryTag := telemetryTagPrefix + driverVersion
	for i, arg := range args {
		if strings.HasPrefix(arg, "--telemetry=") {
			value := strings.TrimPrefix(arg, "--telemetry=")
			if !strings.Contains(value, telemetryTagPrefix) {
				args[i] = "--telemetry=" + telemetryTag + "," + value
			}
			return args
		}
		if arg == "--telemetry" {
			if i+1 < len(args) && !strings.Contains(args[i+1], telemetryTagPrefix) {
				args[i+1] = telemetryTag + "," + args[i+1]
			}
			return args
		}
	}
	klog.V(2).Infof("append --telemetry=%s to mount args", telemetryTag)
	return append(args, "--telemetry="+telemetryTag)
}
