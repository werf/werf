package status

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
)

func gitCommand(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", append([]string{
		"-c", "user.name=werf", "-c", "user.email=werf@example.com", "-c", "commit.gpgsign=false", "-c", "protocol.file.allow=always",
	}, args...)...)
	cmd.Dir = dir
	return cmd
}

func runGit(ctx context.Context, dir string, args ...string) {
	ginkgo.GinkgoHelper()
	output, err := gitCommand(ctx, dir, args...).CombinedOutput()
	gomega.Expect(err).NotTo(gomega.HaveOccurred(), string(output))
}

func writeFile(dir, name, data string) {
	ginkgo.GinkgoHelper()
	gomega.Expect(os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600)).To(gomega.Succeed())
}

func commitFile(ctx context.Context, dir, name, data string) {
	ginkgo.GinkgoHelper()
	writeFile(dir, name, data)
	runGit(ctx, dir, "add", name)
	runGit(ctx, dir, "commit", "-m", name)
}
