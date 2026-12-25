package e2e_build_test

import (
	"archive/tar"
	"context"
	"fmt"
	"io"
	"path"
	"slices"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	. "github.com/onsi/gomega"

	"github.com/werf/werf/v3/pkg/docker"
)

func dockerUsesContainerdStore(ctx context.Context) bool {
	dockerCtx, err := docker.NewContextWithStreams(ctx, io.Discard, io.Discard)
	Expect(err).NotTo(HaveOccurred())
	info, err := docker.Info(dockerCtx)
	Expect(err).NotTo(HaveOccurred())
	return slices.Contains(info.DriverStatus, [2]string{"driver-type", "io.containerd.snapshotter.v1"})
}

type gitOwnershipTestOptions struct {
	setupEnvOptions
	OwnerFirst bool
}

func (opts gitOwnershipTestOptions) env() setupEnvOptions {
	return opts.setupEnvOptions
}

const (
	gitOwnershipDefaultImage = "img-default"
	gitOwnershipOwnedImage   = "img-owned"
)

func gitOwnershipChecks(ownerGroup, fileContent string, extraPaths ...string) []string {
	checks := []string{
		fmt.Sprintf("test %q = \"$(cat /app/file)\"", fileContent),
		fmt.Sprintf("test %q = \"$(stat -c %%u:%%g /app/file)\"", ownerGroup),
		"test -L /app/link",
		fmt.Sprintf("test %q = \"$(stat -c %%u:%%g /app/link)\"", ownerGroup),
		`test "3001:3002" = "$(stat -c %u:%g /outside/target)"`,
		`test "4001:4002" = "$(stat -c %u:%g /app/base-file)"`,
		`test "installed" = "$(cat /sentinel)"`,
		`test "0:0" = "$(stat -c %u:%g /sentinel)"`,
	}

	for _, extraPath := range extraPaths {
		checks = append(checks,
			fmt.Sprintf("test -e %s", extraPath),
			fmt.Sprintf("test %q = \"$(stat -c %%u:%%g %s)\"", ownerGroup, extraPath),
		)

		for dir := path.Dir(extraPath); dir != "/app" && dir != "/"; dir = path.Dir(dir) {
			checks = append(checks,
				fmt.Sprintf("test -d %s", dir),
				fmt.Sprintf("test %q = \"$(stat -c %%u:%%g %s)\"", ownerGroup, dir),
			)
		}
	}

	return checks
}

func remoteImageFile(ctx context.Context, imageName, filePath string) string {
	ref, err := name.ParseReference(imageName, name.Insecure)
	Expect(err).NotTo(HaveOccurred())
	img, err := remote.Image(ref, remote.WithContext(ctx))
	Expect(err).NotTo(HaveOccurred())

	fs := mutate.Extract(img)
	defer fs.Close()

	tr := tar.NewReader(fs)
	for {
		header, err := tr.Next()
		Expect(err).NotTo(HaveOccurred(), "find file %q in image %q", filePath, imageName)

		if path.Clean(header.Name) == filePath {
			content, err := io.ReadAll(tr)
			Expect(err).NotTo(HaveOccurred())
			return string(content)
		}
	}
}
