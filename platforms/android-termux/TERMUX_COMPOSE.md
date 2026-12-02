# Termux Compose — Android app execution subset

This is a deliberately limited Compose-compatible launcher for Umbrel on
unrooted Android/Termux. It is **not Docker Engine**, does not provide kernel
container isolation, and is not a drop-in implementation of every Compose
feature. The goal is to run the subset that can be proven safe and compatible
on the Android app sandbox, and to reject everything else clearly.

## Execution choices

The planner evaluates each service independently:

| Plan | What actually runs | Important boundary |
|---|---|---|
| Native Termux component | A manifest-declared Android/Termux executable, supervised directly by Umbrel | Only explicit `runtimeComponents` declarations use this path today |
| Linux ARM64 userspace | OCI ARM64 rootfs launched through PRoot | Shares Android's kernel and Termux UID; no namespaces, cgroups or container isolation |
| Linux AMD64 userspace | OCI AMD64 rootfs launched through PRoot + `qemu-x86_64` when installed | QEMU user-mode translates userspace instructions; it does not boot another kernel |
| VM Lab required | A service needing a real guest kernel or Docker socket/device/privileged features | The shared VM Lab provisions one Debian ARM64 guest on demand; projects that need guest-kernel or full Compose features are routed together to Docker Compose inside that guest |

The Compose report uses `PROOT` for an OCI Linux ARM64 rootfs, and
`QEMU-USER` for an OCI Linux AMD64 rootfs translated with `qemu-x86_64`.
These are Linux userspace execution paths, not Android/Bionic-native app
execution and not container isolation. The separate Umbrel
`runtimeComponents` contract can launch explicitly declared
`native-termux` components directly as Termux processes.

## Current CLI subset

The `termux-compose` executable supports:

- `config` (YAML), `config --format json`, and `config --images`
- `check` (per-service compatibility report)
- `pull` (pull OCI manifests/blobs for the selected service platform, validate
  and unpack the rootfs)
- `up` (start compatible services in dependency order)
- `ps`, `logs --tail N`, `down`, and `rm --force --stop`

The Umbrel Android branch adds a scoped `docker` CLI shim that accepts
`docker compose ...` and forwards it to this executable. Other Docker CLI
commands are rejected. This shim does not implement the Docker Engine HTTP API
used by arbitrary Docker clients or the full Docker SDK.

## Explicitly blocked or incomplete

The current unrooted runner rejects service definitions that need unsupported
Compose or kernel behavior, including:

- Physical Android host `devices` are refused: QEMU does not pass phone hardware through.
- Bind mounts outside the shared Termux `$HOME` are refused; guest paths are mapped through the 9p home share.
- Published ports require explicit numeric `host:guest` mappings and are forwarded to `127.0.0.1` on the phone. Host ports below 1024, dynamic ports, and port ranges are refused.
- Compose projects with `privileged`, `docker.sock`, `cap_add`, custom network modes, container user switching, build contexts, or parser-unknown keys are routed as a whole to the VM Lab guest. The app is not split across host and guest because that would break service DNS/dependencies.
- `network_mode: host` runs in the guest network namespace, not the Android host network; Android host-network semantics are not provided.
- AMD64 userspace if `qemu-x86_64` is not installed

PRoot shares the host network and does not create per-app network namespaces,
bridge networking, cgroups or a security boundary. A bind volume is writable
according to the Termux app's permissions; read-only enforcement is not yet
complete on every Android PRoot version. Do not expose a Docker-shaped API on
the LAN.

## App compatibility rules

1. Explicit `runtimeComponents` may run as native Termux, PRoot Linux
   userspace, or a configured QEMU VM component. Each component is checked
   separately; a running process is reported from observed process state.
2. Compose apps are enabled only when the signed Termux Compose binary and the
   local CLI shim are installed. The Umbrel manager uses the Compose adapter
   instead of Dockerode image pulls in this mode.
3. An unsupported service blocks the app start rather than being silently
   skipped or reported as running.
4. A project containing a VM-LAB-required service is routed as one group into
   the shared Debian ARM64 guest. The guest is provisioned on demand with
   cloud-init, Docker Engine, Docker Compose, SSH, and qemu-user-static/binfmt
   support. The Android host exposes the Docker proxy and published app ports
   on loopback only. Physical phone devices and bind mounts outside Termux home
   remain unsupported.

## Build and test

From the repository root:

```sh
cd platforms/android-termux
GOWORK=off go vet ./...
GOWORK=off go test -race -count=1 ./...
```

The CI workflow also builds Android ARM64 and Linux ARM64 tools. A green Linux
CI run proves the Linux test environment only; it does not prove that the
S23+ kernel, Android background execution, PRoot, QEMU performance or actual
Umbrel app catalog works on-device.

## Next implementation gates

1. Get the Compose subset's unit, PRoot E2E, and Android ARM64 cross-build
   workflow green.
2. Complete a real Termux test for app install, pull, start, logs, restart,
   stop, uninstall, volumes and reachable app ports.
3. Add a loopback-only Docker API adapter only if Umbrel's remaining
   Dockerode call sites require it; do not point Dockerode at a partial shim.
4. Validate VM Lab first boot, cloud-init, Docker Compose, QMP shutdown,
   port forwarding, shared bind mounts, and recovery on the S23+.
5. Measure QEMU TCG performance, Android process lifetime, RAM, heat and battery;
   keep VM resources capped and ARM64 as the default.


## Umbrel app gateway integration

When a Compose project includes the config-only `app_proxy` service with
`APP_HOST` and `APP_PORT`, the VM Lab renderer removes that marker service,
adds a guest-side `APP_PORT:APP_PORT` publication to the service named by
`APP_HOST`, and registers the matching QEMU loopback forward. Umbrel's host
app gateway then targets `127.0.0.1:APP_PORT`. Pure PRoot projects persist
their backend choice too, so the same gateway targets phone loopback instead
of trying to resolve a non-existent Docker container IP.
