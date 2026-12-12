package buildah

import (
	"fmt"
	"os"
	"testing"
)

const imageCopyTmpDirWorkerEnv = "WERF_TEST_BUILDAH_IMAGE_COPY_TMP_DIR_WORKER"

func TestMain(m *testing.M) {
	if os.Getenv(imageCopyTmpDirWorkerEnv) == "1" {
		os.Exit(runImageCopyTmpDirWorker(os.Args[1:]))
	}
	os.Exit(m.Run())
}

// Prepares the buildah temporary directory in the order NewNativeBuildah does,
// in a process which has not loaded the containers config yet.
func runImageCopyTmpDirWorker(args []string) int {
	driver, graphRoot, configPath := StorageDriver(args[0]), args[1], args[2]

	imageCopyTmpDir, err := writeContainersConfig(configPath, driver, graphRoot)
	if err == nil {
		err = os.Setenv("CONTAINERS_CONF", configPath)
	}
	if err == nil {
		err = createImageCopyTmpDir(imageCopyTmpDir)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}

	return 0
}
