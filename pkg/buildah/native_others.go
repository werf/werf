//go:build !linux
// +build !linux

package buildah

import "context"

func NativeProcessStartupHook() bool {
	panic("not supported")
}

func NewNativeBuildah(ctx context.Context, commonOpts CommonBuildahOpts, opts NativeModeOpts) (Buildah, error) {
	panic("not supported")
}
