# Mint MXC helper

The supported offline WSLC profile requires Windows ARM64, WSL 3.0.5.0 and
kernel 6.18.58.1-1. Other WSL versions and other MXC backends fail closed.
Workload grants must be local directories, without reparse points, and must
not overlap denied paths, image storage or the trusted helper directory.

## Build the helper

Obtain the Microsoft.WSL.Containers 3.0.5 package from Microsoft's
[MXC dependencies feed](https://pkgs.dev.azure.com/shine-oss/mxc/_apis/packaging/feeds/MxcDependencies/nuget/packages/Microsoft.WSL.Containers/versions/3.0.5/content?api-version=7.1-preview.1).
Extract `runtimes\win-arm64\native\wslcsdk.dll` into a trusted local directory.
Verify its Microsoft signature and SHA-256:

```powershell
Get-AuthenticodeSignature C:\trusted\wslc\wslcsdk.dll
Get-FileHash -Algorithm SHA256 C:\trusted\wslc\wslcsdk.dll
# 5420d3219d9e06b7f4df74075ab7d95a6614052cce8164874d7bee5a68f71b63
$env:WSLC_SDK_PATH = 'C:\trusted\wslc'
cargo build --locked --offline --manifest-path native\mint-mxc\Cargo.toml --features wslc
```

The locked Rust dependencies must already be cached for `--offline`. The
helper and DLL are produced under `native\mint-mxc\target\debug`. Keep the
verified DLL beside `mint-mxc.exe`. The controller must trust that directory;
workloads must not be able to write to it.

## Build the rootfs without Docker

Stage these official archives without extracting them:

* [Alpine 3.23.8 aarch64 minirootfs](https://dl-cdn.alpinelinux.org/alpine/v3.23/releases/aarch64/alpine-minirootfs-3.23.8-aarch64.tar.gz), SHA-256
  `3f1bd6811370264cc363bb991ff15ac67621b239ea6e25ff2eb22af3d0641473`.
* [Go 1.27.4 linux-arm64](https://go.dev/dl/go1.27.4.linux-arm64.tar.gz), SHA-256
  `3392582988a273a87ab5043ee1b2c9c17a2c3c00580bf9326c47a2e0aaaeac92`.

Use the actual Go 1.27.4 Windows ARM64 compiler, not a toolchain-selection
shim. From the repository root, in Windows PowerShell 5.1 or later:

```powershell
powershell.exe -NoProfile -File native\mint-mxc\build-image.ps1 `
  -Alpine C:\trusted\alpine-minirootfs-3.23.8-aarch64.tar.gz `
  -GoTar C:\trusted\go1.27.4.linux-arm64.tar.gz `
  -GoExe C:\trusted\go1.27.4\bin\go.exe `
  -Output C:\trusted\mint-wslc-rootfs.tar
```

The script uses only the supplied compiler and Go's standard library. It
checks both input hashes, builds `guest-init`, streams the archives without
extracting them and removes its private build directory. It refuses to
overwrite an output file. The result is an uncompressed rootfs tar with
SHA-256 `a3c18d2887d3d692d8b5fadedc543d6784e3e1dd722f2805a0ef7d9ea4443636`.
The helper rejects any other image hash. The launcher drops all Linux
capability sets, sets `no_new_privs` and waits for an owner start signal
before executing a workload.

Configure WSLC with image name
`mint-wslc-offline:a3c18d2887d3d692d8b5fadedc543d6784e3e1dd722f2805a0ef7d9ea4443636`,
the absolute rootfs tar path and a private existing local storage directory.
The executor uses a unique internal image tag to avoid cached-image reuse.

## Approve the environment

The daemon reads `.mint/environment.yaml` from the repository's default
branch. For the certified image, its contents can be:

```yaml
version: 1
architecture: arm64
rootfs_sha256: a3c18d2887d3d692d8b5fadedc543d6784e3e1dd722f2805a0ef7d9ea4443636
```

Save a local copy as an absolute path, then stage and approve it:

```powershell
mint image stage --descriptor C:\trusted\environment.yaml `
  --asset 'a3c18d2887d3d692d8b5fadedc543d6784e3e1dd722f2805a0ef7d9ea4443636=C:\trusted\mint-wslc-rootfs.tar'
mint image approve --descriptor C:\trusted\environment.yaml
```

The commands prompt for the Mint master password. `--password-stdin` is
available for noninteractive use; do not put passwords in arguments or
scripts. Staging and approval do not certify another image or host profile.
The configured `image_tar` still points to the original verified archive.

## Paths and verification

Commands use guest paths such as `/usr/local/go/bin/go`. Working directories
and filesystem grants use host paths: `C:\work\repo` maps to
`/mnt/c/work/repo`. Guest `PATH` must be explicit, for example
`/usr/local/go/bin:/usr/bin:/bin`. Host paths in `GOCACHE`, `GOPATH`,
`GOMODCACHE`, `GOTMPDIR`, `TMP`, `TEMP`, `TMPDIR` and `GOROOT` are mapped to
guest paths when covered by a grant. Writable directories require writable
grants. Proxy and credential environment variables are rejected.

Run the opt-in end-to-end Go smoke with the built helper and rootfs:

```powershell
$env:MINT_MXC_WSLC_HELPER = (Resolve-Path native\mint-mxc\target\debug\mint-mxc.exe).Path
$env:MINT_WSLC_IMAGE_TAR = 'C:\trusted\mint-wslc-rootfs.tar'
go test -count=1 -run '^TestWSLCGoCheck$' -v ./internal/runtime/mxc
```

The isolated-network, filesystem, IPC, Go and cancellation certification
uses the same image. Cargo test executables load the DLL from `debug\deps`,
so stage the verified DLL there before running:

```powershell
Copy-Item native\mint-mxc\target\debug\wslcsdk.dll native\mint-mxc\target\debug\deps\wslcsdk.dll
$env:MINT_WSLC_CERTIFY = '1'
$env:MINT_WSLC_IMAGE_TAR = 'C:\trusted\mint-wslc-rootfs.tar'
$env:MINT_GO_EXE = 'C:\trusted\go1.27.4\bin\go.exe'
cargo test --locked --offline --manifest-path native\mint-mxc\Cargo.toml --features wslc opt_in_wslc_offline_certification -- --nocapture
```
