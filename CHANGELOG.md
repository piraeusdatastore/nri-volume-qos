# Changelog
All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- Pod annotations `qos.linbit.com/{rbps,wbps,riops,wiops}` set IO limits for all
  CSI volumes of the pod. They override the `VolumeAttachment` limits for the
  keys they set.
- `--live-updates` updates `io.max` of running containers when their pod
  annotations or `VolumeAttachment` limits change, without a restart.
  `--live-updates=dry-run` only logs the changes. The option needs `list` and
  `watch` on pods, which the chart and the manifest now grant.

### Fixed

- Log lines about volume lookups now include the pod and container.
- A CSI volume without a `VolumeAttachment`, for example from a driver that does
  not attach volumes, is no longer logged as an error.

## [0.1.3] - 2026-07-06

### Added

- Helm chart `values.schema.json` validating values (types, enums, and unknown
  keys) at install, upgrade, template, and lint time.

## [0.1.2] - 2026-07-06

### Added

- Helm chart under `charts/nri-volume-qos` for deploying the plugin as a DaemonSet, with configurable image, host paths, RBAC, scheduling, and NRI plugin settings.
- On each published release, the chart is packaged and pushed as an OCI artifact to `ghcr.io/piraeusdatastore/nri-volume-qos`.

### Changed

- `deploy/daemonset.yaml` no longer tolerates all taints; it now relies on the default DaemonSet tolerations, so it no longer schedules onto control-plane or custom-tainted nodes unless tolerations are added.

## [0.1.1] - 2026-06-09

## [0.1.0] - 2026-06-09

### Added

- Initial implementation: an NRI plugin that enforces per-volume IO limits (read/write bandwidth and IOPS) on Kubernetes containers via the Linux cgroup v2 `io.max` interface, driven by QoS metadata on CSI `VolumeAttachment`s. Supports both filesystem and raw block volumes, and runs as a DaemonSet on containerd 1.7+ and CRI-O 1.26+.
- Multi-arch (linux/amd64, linux/arm64) container images, signed with [cosign](https://docs.sigstore.dev/) keyless signing and published from GitHub Actions.

[Unreleased]: https://github.com/piraeusdatastore/nri-volume-qos/compare/v0.1.3...HEAD
[0.1.3]: https://github.com/piraeusdatastore/nri-volume-qos/compare/v0.1.2...v0.1.3
[0.1.2]: https://github.com/piraeusdatastore/nri-volume-qos/compare/v0.1.1...v0.1.2
[0.1.1]: https://github.com/piraeusdatastore/nri-volume-qos/compare/v0.1.0...v0.1.1
[0.1.0]: https://github.com/piraeusdatastore/nri-volume-qos/releases/tag/v0.1.0
