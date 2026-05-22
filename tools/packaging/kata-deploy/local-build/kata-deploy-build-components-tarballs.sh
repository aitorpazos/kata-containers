#!/usr/bin/env bash
#
# Copyright (c) 2026 Kata Contributors
#
# SPDX-License-Identifier: Apache-2.0
#

set -o errexit
set -o nounset
set -o pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
repo_root_dir="$(cd "${script_dir}/../../../.." && pwd)"
build_dir="${repo_root_dir}/build"
component="${1:-all}"

mkdir -p "${build_dir}"

build_kata_deploy_binary() {
	docker buildx build \
		--target rust-builder \
		--output "type=local,dest=${build_dir}/kata-deploy-binary-out" \
		-f "${repo_root_dir}/tools/packaging/kata-deploy/Dockerfile.components" \
		"${repo_root_dir}"

	mkdir -p "${build_dir}/kata-deploy-binary/usr/bin"
	cp "${build_dir}/kata-deploy-binary-out/kata-deploy/bin/kata-deploy" \
		"${build_dir}/kata-deploy-binary/usr/bin/kata-deploy"
	tar --zstd -cf "${build_dir}/kata-deploy-static-kata-deploy-binary.tar.zst" \
		-C "${build_dir}/kata-deploy-binary" .
}

build_nydus_snapshotter_for_coco_guest_pull() {
	docker buildx build \
		--target nydus-binary-downloader \
		--output "type=local,dest=${build_dir}/nydus-snapshotter-out" \
		-f "${repo_root_dir}/tools/packaging/kata-deploy/Dockerfile.components" \
		"${repo_root_dir}"

	mkdir -p "${build_dir}/nydus-snapshotter/opt/kata-artifacts/nydus-snapshotter"
	cp "${build_dir}/nydus-snapshotter-out/opt/nydus-snapshotter/bin/containerd-nydus-grpc" \
		"${build_dir}/nydus-snapshotter/opt/kata-artifacts/nydus-snapshotter/"
	cp "${build_dir}/nydus-snapshotter-out/opt/nydus-snapshotter/bin/nydus-overlayfs" \
		"${build_dir}/nydus-snapshotter/opt/kata-artifacts/nydus-snapshotter/"
	tar --zstd -cf "${build_dir}/kata-deploy-static-nydus-snapshotter-for-coco-guest-pull.tar.zst" \
		-C "${build_dir}/nydus-snapshotter" .
}

case "${component}" in
	kata-deploy-binary) build_kata_deploy_binary ;;
	nydus-snapshotter-for-coco-guest-pull) build_nydus_snapshotter_for_coco_guest_pull ;;
	all)
		build_kata_deploy_binary
		build_nydus_snapshotter_for_coco_guest_pull
		;;
	*)
		echo "Unknown component '${component}'. Expected: kata-deploy-binary, nydus-snapshotter-for-coco-guest-pull, all" >&2
		exit 1
		;;
esac
