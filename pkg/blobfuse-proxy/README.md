# Blobfuse Proxy Development

> blobfuse-proxy start unix socket under `/var/lib/kubelet/plugins/blob.csi.azure.com/blobfuse-proxy.sock` by default

 - make sure all required [Protocol Buffers](https://github.com/protocolbuffers/protobuf) binaries are installed
```console
./hack/install-protoc.sh
```
 - when any change is made to `proto/*.proto` file, run below command to generate
```console
rm pkg/blobfuse-proxy/pb/*.go
protoc --proto_path=pkg/blobfuse-proxy/proto --go-grpc_out=pkg/blobfuse-proxy/pb --go_out=pkg/blobfuse-proxy/pb pkg/blobfuse-proxy/proto/*.proto
```
 - build new blobfuse-proxy binary by running
```console
make blobfuse-proxy
```

## Mount argument compatibility

New drivers call `GetMountCapabilities` before mounting. This RPC reports proxy
transport support without invoking the installed BlobFuse binary (unlike
`GetBlobfuseCapabilities`, which probes BlobFuse features).

When supported, the driver sends `MountAzureBlobRequest.args` (field 4), with one
element per command-line argument. BlobFuse2 requests include the `mount`
subcommand. The proxy preserves these boundaries when adding defaults and
telemetry, including when its host default selects BlobFuse2.

For mixed-version upgrades and downgrades:

| Driver | Proxy | Request format |
| --- | --- | --- |
| New | New | Structured `args` |
| Old | New | Legacy `mountArgs`, decoded at the proxy boundary |
| New | Old | Legacy `mountArgs`, after `GetMountCapabilities` returns `Unimplemented` or reports no structured support |
| Old | Old | Unchanged |

Other capability RPC errors fail the operation; a failed structured mount is
never retried with legacy arguments. Legacy use is logged. When sending to an
old proxy, the new driver rejects empty arguments and arguments containing
whitespace or NUL rather than silently changing their boundaries.

The deprecated `mountArgs` field 1 is retained through the compatibility window
(at least one release cycle); it must not be changed into a repeated field.
When legacy support is retired under the supported-version policy, reserve both
field number 1 and the name `mountArgs`. Retaining this path retains the old
format's parsing limitations; it does not weaken the structured path.

The driver is the only component that tokenizes mount options. It splits each
mount-option entry on whitespace exactly as the legacy transport did, so entries
such as `-o allow_other` or `-o ro --cache-size-mb=1000` produce the same argv as
before; values containing whitespace remain unsupported. The proxy never re-splits
structured `args`. Existing inline-volume validation still applies; structured
transport does not authorize additional options.
