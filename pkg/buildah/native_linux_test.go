package buildah

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/opencontainers/runtime-spec/specs-go"
	"github.com/samber/lo"
	"go.podman.io/buildah/define"
	"go.podman.io/common/libimage"
	containersconfig "go.podman.io/common/pkg/config"
	imagetypes "go.podman.io/image/v5/types"
	"go.podman.io/storage"
	graphdriver "go.podman.io/storage/drivers"
	"golang.org/x/sys/unix"

	"github.com/werf/common-go/pkg/util"
	"github.com/werf/logboek"
	"github.com/werf/werf/v3/pkg/buildah/thirdparty"
)

var _ = Describe("buildah", func() {
	It("avoids repeated storage lookups for tagged project and image ID filters", func() {
		dir := GinkgoT().TempDir()
		store, err := storage.GetStore(storage.StoreOptions{
			RunRoot: filepath.Join(dir, "run"), GraphRoot: filepath.Join(dir, "graph"), GraphDriverName: "vfs",
		})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			_, err := store.Shutdown(false)
			Expect(err).NotTo(HaveOccurred())
		})
		wantedID := fmt.Sprintf("%064x", 1)
		otherID := fmt.Sprintf("%064x", 2)
		for index := 1; index <= 64; index++ {
			names := []string{fmt.Sprintf("localhost/other-%d:stage", index)}
			if index <= 2 {
				names = []string{fmt.Sprintf("localhost/project:stage-%d", index)}
			}
			if index == 1 {
				names = append(names, "localhost/foreign:keep")
			}
			_, err := store.CreateImage(fmt.Sprintf("%064x", index), names, "", "", &storage.ImageOptions{})
			Expect(err).NotTo(HaveOccurred())
		}
		counted := &imageLookupCountingStore{Store: store}
		registriesPath := filepath.Join(dir, "registries.conf")
		Expect(os.WriteFile(registriesPath, []byte("unqualified-search-registries = ['docker.io']\n"), 0o600)).To(Succeed())
		imageRuntime, err := libimage.RuntimeFromStore(counted, &libimage.RuntimeOptions{
			SystemContext: &imagetypes.SystemContext{SystemRegistriesConfPath: registriesPath},
		})
		Expect(err).NotTo(HaveOccurred())
		_, _, lookupErr := imageRuntime.LookupImage("project", nil)
		Expect(errors.Is(lookupErr, storage.ErrImageUnknown)).To(BeTrue(), "short-name lookup must reach storage: %v", lookupErr)
		for _, filter := range []string{"reference=project", "reference=project:*", "id=" + wantedID} {
			counted.imageLookups = 0
			images, err := imageRuntime.ListImages(context.Background(), &libimage.ListImagesOptions{Filters: []string{filter}})
			Expect(err).NotTo(HaveOccurred())
			ids := make([]string, 0, len(images))
			for _, image := range images {
				ids = append(ids, image.ID())
			}
			fmt.Fprintf(GinkgoWriter, "%s: %d storage lookups\n", filter, counted.imageLookups)
			if strings.HasPrefix(filter, "id=") {
				Expect(ids).To(Equal([]string{wantedID}))
			} else {
				Expect(ids).To(ConsistOf(wantedID, otherID))
			}
			if filter == "reference=project" {
				Expect(counted.imageLookups).To(BeNumerically(">=", 64))
			} else {
				Expect(counted.imageLookups).To(BeZero())
			}
		}
	})

	DescribeTable("mapBackendOldFiltersToBuildahImageFilters",
		func(oldFilters []util.Pair[string, string], expectedFilters []string) {
			actual := mapBackendOldFiltersToBuildahImageFilters(oldFilters)
			Expect(actual).To(Equal(expectedFilters))
		},
		Entry(
			"should work with empty input",
			[]util.Pair[string, string]{},
			[]string{},
		),
		Entry(
			"should work with non-empty input",
			[]util.Pair[string, string]{
				util.NewPair("foo", "bar"),
				util.NewPair("key", "value"),
			},
			[]string{"foo=bar", "key=value"},
		),
	)

	Describe("generateStdoutStderr", func() {
		It("should read stderr while it is written", func() {
			_, stderr, stderrBuf := generateStdoutStderr(nil)
			start := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(2)

			go func() {
				defer wg.Done()
				<-start
				for i := 0; i < 1_000; i++ {
					if _, err := stderr.Write([]byte("stderr")); err != nil {
						panic(err)
					}
				}
			}()
			go func() {
				defer wg.Done()
				<-start
				for i := 0; i < 1_000; i++ {
					_ = stderrBuf.String()
				}
			}()

			close(start)
			wg.Wait()

			Expect(stderrBuf.String()).To(HaveLen(6_000))
		})
	})

	DescribeTable("generateNamespaceOptionsAndNetworkPolicy",
		func(network string, expectedPolicy define.NetworkConfigurationPolicy, expectedHost bool) {
			nsOpts, netPolicy, err := generateNamespaceOptionsAndNetworkPolicy(network)
			Expect(err).NotTo(HaveOccurred())
			Expect(netPolicy).To(Equal(expectedPolicy))

			netNs := nsOpts.Find(string(specs.NetworkNamespace))
			Expect(netNs).NotTo(BeNil())
			Expect(netNs.Host).To(Equal(expectedHost))
		},
		Entry("empty network is the default network", "", define.NetworkDefault, false),
		Entry("default network gets its own namespace", "default", define.NetworkDefault, false),
		Entry("host network shares the host namespace", "host", define.NetworkEnabled, true),
		Entry("none disables networking in its own namespace", "none", define.NetworkDisabled, false),
	)

	It("should reject a network mode buildah cannot honor", func() {
		_, _, err := generateNamespaceOptionsAndNetworkPolicy("bridge")
		Expect(err).To(MatchError(ContainSubstring(`unsupported network mode "bridge"`)))
	})

	Describe("generateRegistriesConfig", func() {
		It("should mark http:// mirrors as insecure", func() {
			config, err := generateRegistriesConfig(
				[]string{"http://mirror.example.com"},
				[]string{},
				[]string{},
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(config).To(ContainSubstring(`prefix = "docker.io"`))
			Expect(config).To(ContainSubstring(`location = "docker.io"`))
			Expect(config).To(ContainSubstring(`location = "mirror.example.com"`))
			Expect(config).To(ContainSubstring(`insecure = true`))
		})

		It("should mark https mirrors in insecureRegistries as insecure", func() {
			config, err := generateRegistriesConfig(
				[]string{"https://secure-mirror.example.com"},
				[]string{"secure-mirror.example.com"},
				[]string{},
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(config).To(ContainSubstring(`location = "secure-mirror.example.com"`))
			Expect(config).To(ContainSubstring(`insecure = true`))
		})

		It("should mark https mirrors not in insecureRegistries as secure", func() {
			config, err := generateRegistriesConfig(
				[]string{"https://secure-mirror.example.com"},
				[]string{},
				[]string{},
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(config).To(ContainSubstring(`location = "secure-mirror.example.com"`))
			Expect(config).To(ContainSubstring(`insecure = false`))
		})

		It("should handle multiple mirrors with mixed security", func() {
			config, err := generateRegistriesConfig(
				[]string{
					"http://insecure-http.example.com",
					"https://insecure-https.example.com",
					"https://secure.example.com",
				},
				[]string{"insecure-https.example.com"},
				[]string{},
			)
			Expect(err).NotTo(HaveOccurred())

			// Count insecure = true occurrences (should be 2)
			insecureCount := strings.Count(config, "insecure = true")
			secureCount := strings.Count(config, "insecure = false")
			Expect(insecureCount).To(Equal(2))
			Expect(secureCount).To(Equal(1))
		})

		It("should generate standalone [[registry]] entry for insecure non-mirror registry", func() {
			config, err := generateRegistriesConfig(
				[]string{},
				[]string{"localhost:5000"},
				[]string{"localhost:5000"},
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(config).To(ContainSubstring(`location = "localhost:5000"`))
			Expect(config).To(ContainSubstring(`insecure = true`))
			Expect(config).NotTo(ContainSubstring(`[[registry.mirror]]`))
		})

		It("should not generate standalone registry when insecure host is used only as mirror", func() {
			config, err := generateRegistriesConfig(
				[]string{"http://mirror.local:5000"},
				[]string{"mirror.local:5000"},
				[]string{},
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(strings.Count(config, `location = "mirror.local:5000"`)).To(Equal(1))
			Expect(config).To(ContainSubstring(`[[registry.mirror]]`))
		})

		It("should keep explicit standalone insecure registry when mirror host matches it", func() {
			config, err := generateRegistriesConfig(
				[]string{"https://local-registry.test:32768"},
				[]string{"local-registry.test:32768"},
				[]string{"local-registry.test:32768"},
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(strings.Count(config, `location = "local-registry.test:32768"`)).To(Equal(2))
			Expect(config).To(ContainSubstring(`[[registry.mirror]]`))
			Expect(config).To(ContainSubstring("[[registry]]\nlocation = \"local-registry.test:32768\"\ninsecure = true"))
		})

		It("should generate standalone entries for multiple insecure non-mirror registries", func() {
			config, err := generateRegistriesConfig(
				[]string{},
				[]string{"registry-a.local:5000", "registry-b.local:5001"},
				[]string{"registry-a.local:5000", "registry-b.local:5001"},
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(config).To(ContainSubstring(`location = "registry-a.local:5000"`))
			Expect(config).To(ContainSubstring(`location = "registry-b.local:5001"`))
			insecureCount := strings.Count(config, "insecure = true")
			Expect(insecureCount).To(Equal(2))
		})

		It("should deduplicate identical mirrors from different sources", func() {
			config, err := generateRegistriesConfig(
				[]string{"https://local-registry.test:32768", "https://local-registry.test:32768", "http://dh-mirror.gitverse.ru"},
				[]string{"local-registry.test:32768", "dh-mirror.gitverse.ru"},
				[]string{"local-registry.test:32768"},
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(strings.Count(config, `[[registry.mirror]]`)).To(Equal(2))
			Expect(strings.Count(config, `location = "local-registry.test:32768"`)).To(Equal(2))
		})
	})

	Describe("GetInsecureRegistriesFromConfig", func() {
		var tmpDir string
		var oldHome string

		BeforeEach(func() {
			resetRegistriesConfCache()

			var err error
			tmpDir, err = os.MkdirTemp("", "registries-test")
			Expect(err).NotTo(HaveOccurred())

			oldHome = os.Getenv("HOME")
			os.Setenv("HOME", tmpDir)

			DeferCleanup(func() {
				os.Setenv("HOME", oldHome)
				os.RemoveAll(tmpDir)
			})

			configDir := tmpDir + "/.config/containers"
			Expect(os.MkdirAll(configDir, 0o755)).To(Succeed())
		})

		It("should return empty list when config has no insecure registries", func() {
			configPath := tmpDir + "/.config/containers/registries.conf"
			content := `# Empty registries config
`
			Expect(os.WriteFile(configPath, []byte(content), 0o644)).To(Succeed())

			result, err := GetInsecureRegistriesFromConfig(context.Background())
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeEmpty())
		})

		It("should parse insecure registry", func() {
			configPath := tmpDir + "/.config/containers/registries.conf"
			content := `
[[registry]]
location = "localhost:5000"
insecure = true
`
			Expect(os.WriteFile(configPath, []byte(content), 0o644)).To(Succeed())

			result, err := GetInsecureRegistriesFromConfig(context.Background())
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(ContainElement("localhost:5000"))
		})

		It("should not treat insecure mirror as standalone insecure registry", func() {
			configPath := tmpDir + "/.config/containers/registries.conf"
			content := `
[[registry]]
location = "docker.io"

[[registry.mirror]]
location = "mirror.example.com"
insecure = true
`
			Expect(os.WriteFile(configPath, []byte(content), 0o644)).To(Succeed())

			result, err := GetInsecureRegistriesFromConfig(context.Background())
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeEmpty())
		})

		It("should not treat insecure relocation-style docker.io mirror as standalone insecure registry", func() {
			configPath := tmpDir + "/.config/containers/registries.conf"
			content := `
[[registry]]
prefix = "docker.io"
location = "dh-mirror.gitverse.ru"
insecure = true
`
			Expect(os.WriteFile(configPath, []byte(content), 0o644)).To(Succeed())

			result, err := GetInsecureRegistriesFromConfig(context.Background())
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeEmpty())
		})
	})

	Describe("GetRegistryMirrorsFromConfig", func() {
		var tmpDir string
		var oldHome string

		BeforeEach(func() {
			resetRegistriesConfCache()

			var err error
			tmpDir, err = os.MkdirTemp("", "registries-mirrors-test")
			Expect(err).NotTo(HaveOccurred())

			oldHome = os.Getenv("HOME")
			os.Setenv("HOME", tmpDir)

			DeferCleanup(func() {
				os.Setenv("HOME", oldHome)
				os.RemoveAll(tmpDir)
			})

			configDir := tmpDir + "/.config/containers"
			Expect(os.MkdirAll(configDir, 0o755)).To(Succeed())
		})

		It("should return empty list when config has no mirrors", func() {
			configPath := tmpDir + "/.config/containers/registries.conf"
			content := `# Empty registries config
`
			Expect(os.WriteFile(configPath, []byte(content), 0o644)).To(Succeed())

			result, err := GetRegistryMirrorsFromConfig(context.Background())
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeEmpty())
		})

		It("should parse docker.io mirrors", func() {
			configPath := tmpDir + "/.config/containers/registries.conf"
			content := `
[[registry]]
location = "docker.io"

[[registry.mirror]]
location = "mirror.example.com"

[[registry.mirror]]
location = "mirror2.example.com"
`
			Expect(os.WriteFile(configPath, []byte(content), 0o644)).To(Succeed())

			result, err := GetRegistryMirrorsFromConfig(context.Background())
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(HaveLen(2))
			Expect(result).To(ContainElement("https://mirror.example.com"))
			Expect(result).To(ContainElement("https://mirror2.example.com"))
		})

		It("should ignore mirrors for non-docker.io registries", func() {
			configPath := tmpDir + "/.config/containers/registries.conf"
			content := `
[[registry]]
location = "quay.io"

[[registry.mirror]]
location = "quay-mirror.example.com"
`
			Expect(os.WriteFile(configPath, []byte(content), 0o644)).To(Succeed())

			result, err := GetRegistryMirrorsFromConfig(context.Background())
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeEmpty())
		})

		It("should deduplicate mirrors", func() {
			configPath := tmpDir + "/.config/containers/registries.conf"
			content := `
[[registry]]
location = "docker.io"

[[registry.mirror]]
location = "mirror.example.com"

[[registry.mirror]]
location = "mirror.example.com"
`
			Expect(os.WriteFile(configPath, []byte(content), 0o644)).To(Succeed())

			result, err := GetRegistryMirrorsFromConfig(context.Background())
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(HaveLen(1))
			Expect(result).To(ContainElement("https://mirror.example.com"))
		})

		It("should return nil when no config file exists", func() {
			envConfigPath := tmpDir + "/absent-registries.conf"
			Expect(os.MkdirAll(envConfigPath+".d", 0o755)).To(Succeed())
			GinkgoT().Setenv("CONTAINERS_REGISTRIES_CONF", envConfigPath)

			result, err := GetRegistryMirrorsFromConfig(context.Background())
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeNil())
		})

		It("should treat relocation as mirror (prefix=docker.io, location=mirror-host)", func() {
			configPath := tmpDir + "/.config/containers/registries.conf"
			content := `
[[registry]]
prefix = "docker.io"
location = "dh-mirror.gitverse.ru"
insecure = true
`
			Expect(os.WriteFile(configPath, []byte(content), 0o644)).To(Succeed())

			result, err := GetRegistryMirrorsFromConfig(context.Background())
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(HaveLen(1))
			Expect(result).To(ContainElement("http://dh-mirror.gitverse.ru"))
		})

		It("should not treat docker.io location as mirror", func() {
			configPath := tmpDir + "/.config/containers/registries.conf"
			content := `
[[registry]]
prefix = "docker.io"
location = "docker.io"

[[registry.mirror]]
location = "mirror.example.com"
`
			Expect(os.WriteFile(configPath, []byte(content), 0o644)).To(Succeed())

			result, err := GetRegistryMirrorsFromConfig(context.Background())
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(HaveLen(1))
			Expect(result).To(ContainElement("https://mirror.example.com"))
		})

		It("should keep insecure mirror as http scheme", func() {
			configPath := tmpDir + "/.config/containers/registries.conf"
			content := `
[[registry]]
location = "docker.io"

[[registry.mirror]]
location = "mirror.example.com"
insecure = true
`
			Expect(os.WriteFile(configPath, []byte(content), 0o644)).To(Succeed())

			result, err := GetRegistryMirrorsFromConfig(context.Background())
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(HaveLen(1))
			Expect(result).To(ContainElement("http://mirror.example.com"))
		})

		It("should keep insecure relocation mirror as http scheme", func() {
			configPath := tmpDir + "/.config/containers/registries.conf"
			content := `
[[registry]]
prefix = "docker.io"
location = "dh-mirror.gitverse.ru"
insecure = true
`
			Expect(os.WriteFile(configPath, []byte(content), 0o644)).To(Succeed())

			result, err := GetRegistryMirrorsFromConfig(context.Background())
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(HaveLen(1))
			Expect(result).To(ContainElement("http://dh-mirror.gitverse.ru"))
		})
	})

	Describe("registries.conf real-world docker.io mirror with standalone insecure registry", func() {
		var tmpDir string
		var oldHome string

		BeforeEach(func() {
			resetRegistriesConfCache()

			var err error
			tmpDir, err = os.MkdirTemp("", "registries-realworld-test")
			Expect(err).NotTo(HaveOccurred())

			oldHome = os.Getenv("HOME")
			os.Setenv("HOME", tmpDir)

			DeferCleanup(func() {
				os.Setenv("HOME", oldHome)
				os.RemoveAll(tmpDir)
			})

			configDir := tmpDir + "/.config/containers"
			Expect(os.MkdirAll(configDir, 0o755)).To(Succeed())
		})

		It("should parse docker.io mirror and standalone insecure registry from the same config", func() {
			configPath := tmpDir + "/.config/containers/registries.conf"
			content := `
[[registry]]
prefix = "docker.io"
location = "docker.io"

[[registry.mirror]]
location = "local-registry.test:32768"
insecure = true

[[registry]]
location = "local-registry.test:32768"
insecure = true
`
			Expect(os.WriteFile(configPath, []byte(content), 0o644)).To(Succeed())

			mirrors, err := GetRegistryMirrorsFromConfig(context.Background())
			Expect(err).NotTo(HaveOccurred())
			Expect(mirrors).To(ContainElement("http://local-registry.test:32768"))

			insecureRegs, err := GetInsecureRegistriesFromConfig(context.Background())
			Expect(err).NotTo(HaveOccurred())
			Expect(insecureRegs).To(ContainElement("local-registry.test:32768"))
		})
	})

	Describe("registries.conf path precedence", func() {
		var tmpDir string
		var oldHome string
		var oldContainersRegistriesConf string

		BeforeEach(func() {
			resetRegistriesConfCache()

			var err error
			tmpDir, err = os.MkdirTemp("", "registries-paths-test")
			Expect(err).NotTo(HaveOccurred())

			oldHome = os.Getenv("HOME")
			oldContainersRegistriesConf = os.Getenv("CONTAINERS_REGISTRIES_CONF")

			os.Setenv("HOME", tmpDir)
			os.Unsetenv("CONTAINERS_REGISTRIES_CONF")

			DeferCleanup(func() {
				os.Setenv("HOME", oldHome)
				os.Setenv("CONTAINERS_REGISTRIES_CONF", oldContainersRegistriesConf)
				os.RemoveAll(tmpDir)
			})

			Expect(os.MkdirAll(tmpDir+"/.config/containers", 0o755)).To(Succeed())
		})

		It("should read HOME config by default", func() {
			configPath := tmpDir + "/.config/containers/registries.conf"
			content := `
[[registry]]
location = "docker.io"

[[registry.mirror]]
location = "home-mirror.example.com"
`
			Expect(os.WriteFile(configPath, []byte(content), 0o644)).To(Succeed())

			result, err := GetRegistryMirrorsFromConfig(context.Background())
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(ContainElement("https://home-mirror.example.com"))
		})

		It("should read CONTAINERS_REGISTRIES_CONF", func() {
			homeConfigPath := tmpDir + "/.config/containers/registries.conf"
			envConfigPath := tmpDir + "/custom-registries.conf"
			Expect(os.WriteFile(homeConfigPath, []byte(`
[[registry]]
location = "docker.io"

[[registry.mirror]]
location = "home-mirror.example.com"
`), 0o644)).To(Succeed())
			Expect(os.WriteFile(envConfigPath, []byte(`
[[registry]]
location = "docker.io"

[[registry.mirror]]
location = "env-mirror.example.com"
`), 0o644)).To(Succeed())
			os.Setenv("CONTAINERS_REGISTRIES_CONF", envConfigPath)

			result, err := GetRegistryMirrorsFromConfig(context.Background())
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(ContainElement("https://env-mirror.example.com"))
			Expect(result).NotTo(ContainElement("https://home-mirror.example.com"))
		})

		It("should use only CONTAINERS_REGISTRIES_CONF and its neighboring drop-in dir", func() {
			homeConfigPath := tmpDir + "/.config/containers/registries.conf"
			envConfigPath := tmpDir + "/custom-registries.conf"
			homeDropInDir := tmpDir + "/.config/containers/registries.conf.d"
			envDropInDir := envConfigPath + ".d"

			Expect(os.WriteFile(homeConfigPath, []byte(`# base home config is ignored when env config is set
`), 0o644)).To(Succeed())
			Expect(os.WriteFile(envConfigPath, []byte(`
[[registry]]
location = "docker.io"

[[registry.mirror]]
location = "env-mirror.example.com"
`), 0o644)).To(Succeed())
			Expect(os.MkdirAll(homeDropInDir, 0o755)).To(Succeed())
			Expect(os.WriteFile(homeDropInDir+"/10-insecure.conf", []byte(`
[[registry]]
location = "home-dropin-registry.example.com"
insecure = true
`), 0o644)).To(Succeed())
			Expect(os.MkdirAll(envDropInDir, 0o755)).To(Succeed())
			Expect(os.WriteFile(envDropInDir+"/10-insecure.conf", []byte(`
[[registry]]
location = "env-dropin-registry.example.com"
insecure = true
`), 0o644)).To(Succeed())
			os.Setenv("CONTAINERS_REGISTRIES_CONF", envConfigPath)

			mirrors, err := GetRegistryMirrorsFromConfig(context.Background())
			Expect(err).NotTo(HaveOccurred())
			Expect(mirrors).To(ContainElement("https://env-mirror.example.com"))

			insecureRegs, err := GetInsecureRegistriesFromConfig(context.Background())
			Expect(err).NotTo(HaveOccurred())
			Expect(insecureRegs).To(ContainElement("env-dropin-registry.example.com"))
			Expect(insecureRegs).NotTo(ContainElement("home-dropin-registry.example.com"))
		})

		It("should read mirrors from registries.conf.d drop-ins", func() {
			configPath := tmpDir + "/.config/containers/registries.conf"
			dropInDir := configPath + ".d"
			Expect(os.WriteFile(configPath, []byte(`
[[registry]]
location = "docker.io"
`), 0o644)).To(Succeed())
			Expect(os.MkdirAll(dropInDir, 0o755)).To(Succeed())
			Expect(os.WriteFile(dropInDir+"/10-mirror.conf", []byte(`
[[registry]]
location = "docker.io"

[[registry.mirror]]
location = "dropin-mirror.example.com"
insecure = true
`), 0o644)).To(Succeed())

			result, err := GetRegistryMirrorsFromConfig(context.Background())
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(ContainElement("http://dropin-mirror.example.com"))
		})

		It("should read standalone insecure registries from registries.conf.d drop-ins", func() {
			configPath := tmpDir + "/.config/containers/registries.conf"
			dropInDir := configPath + ".d"
			Expect(os.WriteFile(configPath, []byte("# base\n"), 0o644)).To(Succeed())
			Expect(os.MkdirAll(dropInDir, 0o755)).To(Succeed())
			Expect(os.WriteFile(dropInDir+"/20-insecure.conf", []byte(`
[[registry]]
location = "dropin-registry.example.com"
insecure = true
`), 0o644)).To(Succeed())

			result, err := GetInsecureRegistriesFromConfig(context.Background())
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(ContainElement("dropin-registry.example.com"))
		})

		It("should merge multiple registries.conf.d drop-ins in lexicographic order", func() {
			configPath := tmpDir + "/.config/containers/registries.conf"
			dropInDir := configPath + ".d"
			Expect(os.WriteFile(configPath, []byte(`
[[registry]]
location = "docker.io"
`), 0o644)).To(Succeed())
			Expect(os.MkdirAll(dropInDir, 0o755)).To(Succeed())
			Expect(os.WriteFile(dropInDir+"/10-first.conf", []byte(`
[[registry]]
location = "docker.io"

[[registry.mirror]]
location = "first-mirror.example.com"
`), 0o644)).To(Succeed())
			Expect(os.WriteFile(dropInDir+"/20-second.conf", []byte(`
[[registry]]
location = "docker.io"

[[registry.mirror]]
location = "second-mirror.example.com"
`), 0o644)).To(Succeed())

			result, err := GetRegistryMirrorsFromConfig(context.Background())
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal([]string{"https://first-mirror.example.com", "https://second-mirror.example.com"}))
		})

		It("should deduplicate mirrors between base config and drop-ins", func() {
			configPath := tmpDir + "/.config/containers/registries.conf"
			dropInDir := configPath + ".d"
			Expect(os.WriteFile(configPath, []byte(`
[[registry]]
location = "docker.io"

[[registry.mirror]]
location = "same-mirror.example.com"
`), 0o644)).To(Succeed())
			Expect(os.MkdirAll(dropInDir, 0o755)).To(Succeed())
			Expect(os.WriteFile(dropInDir+"/10-duplicate.conf", []byte(`
[[registry]]
location = "docker.io"

[[registry.mirror]]
location = "same-mirror.example.com"
insecure = true
`), 0o644)).To(Succeed())

			result, err := GetRegistryMirrorsFromConfig(context.Background())
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal([]string{"https://same-mirror.example.com"}))
		})

		It("should deduplicate insecure registries between base config and drop-ins", func() {
			configPath := tmpDir + "/.config/containers/registries.conf"
			dropInDir := configPath + ".d"
			Expect(os.WriteFile(configPath, []byte(`
[[registry]]
location = "same-registry.example.com"
insecure = true
`), 0o644)).To(Succeed())
			Expect(os.MkdirAll(dropInDir, 0o755)).To(Succeed())
			Expect(os.WriteFile(dropInDir+"/10-duplicate.conf", []byte(`
[[registry]]
location = "same-registry.example.com"
insecure = true
`), 0o644)).To(Succeed())

			result, err := GetInsecureRegistriesFromConfig(context.Background())
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal([]string{"same-registry.example.com"}))
		})

		It("should fallback to registries.conf.d on invalid base registries.conf", func() {
			configPath := tmpDir + "/.config/containers/registries.conf"
			dropInDir := configPath + ".d"
			Expect(os.WriteFile(configPath, []byte(`
invalid config
`), 0o644)).To(Succeed())
			Expect(os.MkdirAll(dropInDir, 0o755)).To(Succeed())
			Expect(os.WriteFile(dropInDir+"/10-valid.conf", []byte(`
[[registry]]
location = "docker.io"

[[registry.mirror]]
location = "dropin-mirror.example.com"
`), 0o644)).To(Succeed())

			result, err := GetRegistryMirrorsFromConfig(context.Background())
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(ContainElement("https://dropin-mirror.example.com"))
		})
	})

	Describe("stderr handling", func() {
		It("should stream stderr to the log writer without keeping a copy for the error", func() {
			logWriter := &bytes.Buffer{}
			stdout, stderr, stderrBuf := generateStdoutStderr(logWriter)
			fmt.Fprint(stdout, "out\n")
			fmt.Fprint(stderr, "MARKER-STDERR-LINE\n")

			Expect(logWriter.String()).To(Equal("out\nMARKER-STDERR-LINE\n"))
			Expect(stderrBuf.String()).To(BeEmpty())

			err := wrapStderrError("RunCommand failed", stderrBuf, errors.New("exit status 1"))
			Expect(err.Error()).To(Equal("RunCommand failed: exit status 1"))
		})

		It("should keep stderr for the error and drop stdout when there is no log writer", func() {
			stdout, stderr, stderrBuf := generateStdoutStderr(nil)
			Expect(stdout).To(Equal(io.Discard))
			fmt.Fprint(stderr, "MARKER-STDERR-LINE\n")

			err := wrapStderrError("RunCommand failed", stderrBuf, errors.New("exit status 1"))
			Expect(err.Error()).To(Equal("RunCommand failed:\nMARKER-STDERR-LINE\n\nexit status 1"))
		})
	})

	Describe("buildah temporary directory", func() {
		var graphRoot, storageTmpDir string

		// A new process per case: the containers config is loaded once per process, and loading it exports TMPDIR set in the config.
		prepareTmpDir := func(driver StorageDriver, tmpdir, overrideConfig string) (string, error) {
			executable, err := os.Executable()
			Expect(err).NotTo(HaveOccurred())
			configPath := filepath.Join(GinkgoT().TempDir(), "containers.conf")

			cmd := exec.Command(executable, string(driver), graphRoot, configPath)
			cmd.Env = lo.Reject(os.Environ(), func(entry string, _ int) bool {
				name, _, _ := strings.Cut(entry, "=")
				return name == "TMPDIR" || name == "CONTAINERS_CONF" || name == "CONTAINERS_CONF_OVERRIDE"
			})
			cmd.Env = append(cmd.Env, imageCopyTmpDirWorkerEnv+"=1")
			if tmpdir != "" {
				cmd.Env = append(cmd.Env, "TMPDIR="+tmpdir)
			}
			if overrideConfig != "" {
				overridePath := filepath.Join(GinkgoT().TempDir(), "override.conf")
				Expect(os.WriteFile(overridePath, []byte(overrideConfig), 0o600)).To(Succeed())
				cmd.Env = append(cmd.Env, "CONTAINERS_CONF_OVERRIDE="+overridePath)
			}

			output, err := cmd.CombinedOutput()

			return string(output), err
		}

		occupy := func(path string) {
			Expect(os.MkdirAll(filepath.Dir(path), 0o700)).To(Succeed())
			Expect(os.WriteFile(path, nil, 0o600)).To(Succeed())
		}

		BeforeEach(func() {
			graphRoot = filepath.Join(GinkgoT().TempDir(), `storage "of" a user`)
			storageTmpDir = filepath.Join(graphRoot, "tmp")
		})

		DescribeTable("writeContainersConfig",
			func(driver StorageDriver, expectStorageTmpDir bool) {
				configPath := filepath.Join(GinkgoT().TempDir(), "containers.conf")

				imageCopyTmpDir, err := writeContainersConfig(configPath, driver, graphRoot)
				Expect(err).NotTo(HaveOccurred())

				GinkgoT().Setenv("CONTAINERS_CONF", configPath)
				GinkgoT().Setenv("CONTAINERS_CONF_OVERRIDE", "")
				// Setenv is what restores the variable afterwards.
				GinkgoT().Setenv("TMPDIR", "")
				Expect(os.Unsetenv("TMPDIR")).To(Succeed())
				config, err := containersconfig.New(nil)
				Expect(err).NotTo(HaveOccurred())

				actual, err := config.ImageCopyTmpDir()
				Expect(err).NotTo(HaveOccurred())
				if expectStorageTmpDir {
					Expect(imageCopyTmpDir).To(Equal(storageTmpDir))
					Expect(actual).To(Equal(imageCopyTmpDir))
				} else {
					Expect(imageCopyTmpDir).To(BeEmpty())
					Expect(actual).To(Equal("/var/tmp"))
				}
				Expect(config.Engine.OCIRuntime).To(Equal("runc"))
				Expect(config.Network.NetworkBackend).To(Equal("netavark"))
				Expect(config.Network.DefaultRootlessNetworkCmd).To(Equal("pasta"))
			},
			Entry("overlay driver: the tmp directory of the storage", StorageDriverOverlay, true),
			Entry("vfs driver: the default directory", StorageDriverVFS, false),
		)

		Describe("createImageCopyTmpDir in a new werf process", func() {
			DescribeTable("should create the tmp directory of the storage when buildah is going to use it",
				func(overrideConfig string) {
					output, err := prepareTmpDir(StorageDriverOverlay, "", overrideConfig)
					Expect(err).NotTo(HaveOccurred(), output)
					Expect(storageTmpDir).To(BeADirectory())
				},
				Entry("no override config", ""),
				Entry("the override config changes only the network", "[network]\ndefault_rootless_network_cmd=\"slirp4netns\"\n"),
			)

			It("should fail when the directory buildah is going to use cannot be created", func() {
				occupy(storageTmpDir)

				output, err := prepareTmpDir(StorageDriverOverlay, "", "")
				Expect(err).To(HaveOccurred())
				Expect(output).To(ContainSubstring("create dir"))
			})

			DescribeTable("should not touch the storage when buildah is going to use another directory",
				func(tmpdirSet bool, overrideConfig string) {
					var tmpdir string
					if tmpdirSet {
						tmpdir = GinkgoT().TempDir()
					}
					occupy(storageTmpDir)

					output, err := prepareTmpDir(StorageDriverOverlay, tmpdir, overrideConfig)
					Expect(err).NotTo(HaveOccurred(), output)
					Expect(storageTmpDir).To(BeARegularFile())
				},
				Entry("TMPDIR is set", true, ""),
				Entry("the override config sets image_copy_tmp_dir", false, "[engine]\nimage_copy_tmp_dir=\"/another/tmp\"\n"),
				Entry("the override config sets image_copy_tmp_dir to a value buildah rejects", false, "[engine]\nimage_copy_tmp_dir=\"another/tmp\"\n"),
				Entry("the override config sets TMPDIR", false, "[engine]\nenv=[\"TMPDIR=/another/tmp\"]\n"),
				Entry("the override config cannot be loaded", false, "[engine\n"),
			)

			It("should do nothing when buildah keeps its default directory", func() {
				output, err := prepareTmpDir(StorageDriverVFS, "", "")
				Expect(err).NotTo(HaveOccurred(), output)
				Expect(graphRoot).NotTo(BeAnExistingFile())
			})
		})
	})

	Describe("fuse-overlayfs warning", func() {
		const (
			warningHeader      = "Buildah storage /storage uses fuse-overlayfs instead of native OverlayFS, which makes builds slower.\n"
			onOverlayfsReason  = " is located on overlayfs (typically the root filesystem of a container), where native OverlayFS does not work."
			rememberedReason   = "The storage was used with fuse-overlayfs before and keeps using it."
			cachedCheckReason  = "The native OverlayFS check failed, in this run or earlier, so the storage was set up with fuse-overlayfs and keeps using it."
			unsupportedReason  = "Native OverlayFS is not supported for the storage directory."
			newStorageAdvice   = " To switch to native OverlayFS, start with a new empty storage in a location which supports it: mount a new empty volume to /storage itself, not to its subdirectories."
			newContainerAdvice = " Do it in a new container (on a host, after a reboot): the failed native OverlayFS check is cached in /run-root/overlay-false and is not repeated until then."
			keepStorageAdvice  = " Images and containers of the current storage are not carried over, so keep it until they are no longer needed."
		)

		var graphRoot, driverHome, runRoot string

		fsMagicOf := func(dir string) graphdriver.FsMagic {
			var stat unix.Statfs_t
			Expect(unix.Statfs(dir, &stat)).To(Succeed())
			return graphdriver.FsMagic(stat.Type)
		}

		isOnOverlayfs := func(dir string) bool {
			return fsMagicOf(dir) == graphdriver.FsMagicOverlay
		}

		writeFlag := func(dir, value string) {
			Expect(os.WriteFile(filepath.Join(dir, ".has-mount-program"), []byte(value), 0o600)).To(Succeed())
		}

		installFuseOverlayfs := func() string {
			path := filepath.Join(GinkgoT().TempDir(), "fuse-overlayfs")
			// A script would not be found as an executable when the temp dir is mounted noexec.
			Expect(os.Symlink("/bin/sh", path)).To(Succeed())
			GinkgoT().Setenv("PATH", filepath.Dir(path))
			return path
		}

		captureLog := func() (context.Context, *bytes.Buffer) {
			output := &bytes.Buffer{}
			return logboek.NewContext(context.Background(), logboek.NewLogger(output, output)), output
		}

		BeforeEach(func() {
			graphRoot = GinkgoT().TempDir()
			driverHome = filepath.Join(graphRoot, "overlay")
			Expect(os.Mkdir(driverHome, 0o700)).To(Succeed())
			runRoot = GinkgoT().TempDir()
		})

		DescribeTable("hasMountProgramFlag",
			func(graphRootFlag, driverHomeFlag string, expected bool) {
				if graphRootFlag != "" {
					writeFlag(graphRoot, graphRootFlag)
				}
				if driverHomeFlag != "" {
					writeFlag(driverHome, driverHomeFlag)
				}

				actual, err := hasMountProgramFlag(graphRoot, driverHome)
				Expect(err).NotTo(HaveOccurred())
				Expect(actual).To(Equal(expected))
			},
			Entry("no flags", "", "", false),
			Entry("both flags are false", "false", "false", false),
			Entry("only the first directory is flagged", "true", "false", true),
			Entry("only the last directory is flagged", "false", "true", true),
			Entry("flag with a trailing newline", "", "true\n", true),
		)

		DescribeTable("hasMountProgramFlag should not guess the meaning of an unexpected flag",
			func(content string) {
				writeFlag(driverHome, content)

				_, err := hasMountProgramFlag(graphRoot, driverHome)
				Expect(err).To(MatchError(ContainSubstring("unexpected content")))
			},
			Entry("a file caught while it is rewritten", ""),
			Entry("neither true nor false", "yes"),
		)

		DescribeTable("getFuseOverlayfsWarning should stay silent when fuse-overlayfs is not in use",
			func(graphRootFlag, driverHomeFlag string, fuseOverlayfsInstalled bool) {
				if graphRootFlag != "" {
					writeFlag(graphRoot, graphRootFlag)
				}
				if driverHomeFlag != "" {
					writeFlag(driverHome, driverHomeFlag)
				}
				if fuseOverlayfsInstalled {
					installFuseOverlayfs()
				} else {
					GinkgoT().Setenv("PATH", GinkgoT().TempDir())
				}

				warning, err := getFuseOverlayfsWarning(graphRoot, runRoot, true)
				Expect(err).NotTo(HaveOccurred())
				Expect(warning).To(BeEmpty())
			},
			Entry("the driver is not flagged", "", "false", true),
			Entry("the driver has no flag", "", "", true),
			Entry("only the graph root is flagged", "true", "false", true),
			Entry("the driver is flagged but fuse-overlayfs is not installed", "", "true", false),
		)

		DescribeTable("getFuseOverlayfsWarning should name the reason",
			func(mountProgramRemembered bool, cachedCheckFailure, expectedReason string) {
				writeFlag(driverHome, "true")
				installFuseOverlayfs()
				if cachedCheckFailure != "" {
					path := filepath.Join(runRoot, cachedCheckFailure)
					Expect(os.MkdirAll(filepath.Dir(path), 0o700)).To(Succeed())
					Expect(os.WriteFile(path, nil, 0o600)).To(Succeed())
				}
				// A temp dir on overlayfs is a reason by itself, and the one reported first.
				if isOnOverlayfs(graphRoot) {
					expectedReason = graphRoot + onOverlayfsReason
				}

				warning, err := getFuseOverlayfsWarning(graphRoot, runRoot, mountProgramRemembered)
				Expect(err).NotTo(HaveOccurred())
				Expect(warning).To(HavePrefix("Buildah storage " + graphRoot + " uses fuse-overlayfs instead of native OverlayFS, which makes builds slower.\n" + expectedReason))
				if cachedCheckFailure == "" {
					Expect(warning).NotTo(ContainSubstring("new container"))
				} else {
					Expect(warning).To(ContainSubstring(" Do it in a new container (on a host, after a reboot): the failed native OverlayFS check is cached in " + filepath.Join(runRoot, cachedCheckFailure) + " and"))
				}
			},
			Entry("the storage was used with fuse-overlayfs before", true, "", rememberedReason),
			Entry("previous usage is reported before a cached check", true, "overlay-false", rememberedReason),
			Entry("a failed check cached by werf", false, "overlay-false", cachedCheckReason),
			Entry("a failed check cached by the driver", false, "overlay/overlay-false", cachedCheckReason),
			Entry("no known reason", false, "", unsupportedReason),
		)

		DescribeTable("findCachedOverlayCheckFailure",
			func(cacheFiles, unreadableCacheFiles []string, expected string) {
				for _, cacheFile := range append(cacheFiles, unreadableCacheFiles...) {
					Expect(os.MkdirAll(filepath.Dir(filepath.Join(runRoot, cacheFile)), 0o700)).To(Succeed())
				}
				for _, cacheFile := range cacheFiles {
					Expect(os.WriteFile(filepath.Join(runRoot, cacheFile), nil, 0o600)).To(Succeed())
				}
				for _, cacheFile := range unreadableCacheFiles {
					// A dangling symlink exists but cannot be read, by root as well.
					Expect(os.Symlink(filepath.Join(runRoot, "missing"), filepath.Join(runRoot, cacheFile))).To(Succeed())
				}
				if expected != "" {
					expected = filepath.Join(runRoot, expected)
				}

				Expect(findCachedOverlayCheckFailure(runRoot)).To(Equal(expected))
			},
			Entry("no cached results", nil, nil, ""),
			Entry("only successful checks", []string{"overlay-true", "overlay/overlay-true"}, nil, ""),
			Entry("a successful check overrides a failed one in the same directory", []string{"overlay-true", "overlay-false"}, nil, ""),
			Entry("a successful check of the driver overrides its failed one", []string{"overlay/overlay-true", "overlay/overlay-false"}, nil, ""),
			Entry("a successful check of werf does not override a failed one of the driver", []string{"overlay-true", "overlay/overlay-false"}, nil, "overlay/overlay-false"),
			Entry("a successful check of the driver does not override a failed one of werf", []string{"overlay-false", "overlay/overlay-true"}, nil, "overlay-false"),
			Entry("an unreadable successful check does not override a failed one", []string{"overlay-false"}, []string{"overlay-true"}, "overlay-false"),
			Entry("an unreadable failed check is not reported", nil, []string{"overlay-false", "overlay/overlay-false"}, ""),
		)

		It("statFSMagic should report the filesystem of the directory itself, not of its parent", func() {
			fsMagic, err := statFSMagic("/proc")
			Expect(err).NotTo(HaveOccurred())
			Expect(fsMagic).To(Equal(graphdriver.FsMagic(unix.PROC_SUPER_MAGIC)))
		})

		Describe("findStorageDirOnFilesystem", func() {
			It("should report the graph root first", func() {
				actual, err := findStorageDirOnFilesystem(fsMagicOf(graphRoot), graphRoot)
				Expect(err).NotTo(HaveOccurred())
				Expect(actual).To(Equal(graphRoot))
			})

			It("should report the driver directory located on another filesystem than the graph root", func() {
				if _, err := os.Stat("/dev/shm"); os.IsNotExist(err) {
					Skip("cross-filesystem fixture needs /dev/shm")
				} else {
					Expect(err).NotTo(HaveOccurred())
				}
				driverDir, err := os.MkdirTemp("/dev/shm", "werf-buildah-test-")
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(func() { Expect(os.RemoveAll(driverDir)).To(Succeed()) })
				if fsMagicOf(driverDir) == fsMagicOf(graphRoot) {
					Skip("temporary directories share a filesystem type")
				}
				// statfs follows the symlink, which stands for a separate mount in the driver directory.
				Expect(os.Remove(driverHome)).To(Succeed())
				Expect(os.Symlink(driverDir, driverHome)).To(Succeed())

				actual, err := findStorageDirOnFilesystem(fsMagicOf(driverDir), graphRoot)
				Expect(err).NotTo(HaveOccurred())
				Expect(actual).To(Equal(driverHome))
			})

			It("should report nothing when neither directory is on the filesystem", func() {
				actual, err := findStorageDirOnFilesystem(graphdriver.FsMagic(unix.PROC_SUPER_MAGIC), graphRoot)
				Expect(err).NotTo(HaveOccurred())
				Expect(actual).To(BeEmpty())
			})
		})

		DescribeTable("formatFuseOverlayfsWarning",
			func(usage fuseOverlayfsUsage, expectedReason string) {
				usage.GraphRoot = "/storage"

				Expect(formatFuseOverlayfsWarning(usage)).To(Equal(warningHeader + expectedReason))
			},
			Entry("storage on overlayfs", fuseOverlayfsUsage{DirOnOverlayfs: "/storage"}, "/storage"+onOverlayfsReason+newStorageAdvice+keepStorageAdvice),
			Entry("driver home on overlayfs wins over the other reasons",
				fuseOverlayfsUsage{DirOnOverlayfs: "/storage/overlay", MountProgramRemembered: true, CachedCheckFailure: "/run-root/overlay-false"},
				"/storage/overlay"+onOverlayfsReason+newStorageAdvice+newContainerAdvice+keepStorageAdvice),
			Entry("storage used with fuse-overlayfs before needs only a new storage", fuseOverlayfsUsage{MountProgramRemembered: true}, rememberedReason+newStorageAdvice+keepStorageAdvice),
			Entry("storage used with fuse-overlayfs before and a cached failed check",
				fuseOverlayfsUsage{MountProgramRemembered: true, CachedCheckFailure: "/run-root/overlay-false"},
				rememberedReason+newStorageAdvice+newContainerAdvice+keepStorageAdvice),
			Entry("failed check is cached", fuseOverlayfsUsage{CachedCheckFailure: "/run-root/overlay-false"}, cachedCheckReason+newStorageAdvice+newContainerAdvice+keepStorageAdvice),
			Entry("no known reason", fuseOverlayfsUsage{}, unsupportedReason),
		)

		Describe("openStorage", func() {
			overlayStoreOptions := func() *thirdparty.StoreOptions {
				return &thirdparty.StoreOptions{
					RunRoot:         runRoot,
					GraphRoot:       graphRoot,
					GraphDriverName: "overlay",
					// Making the driver home a private mount needs privileges the test may not have.
					GraphDriverOptions: []string{"overlay.mount_program=" + installFuseOverlayfs(), "overlay.skip_mount_home=true"},
				}
			}

			It("should warn about fuse-overlayfs and name previous usage only for a storage used with it before the open", func() {
				storeOpts := overlayStoreOptions()
				open := func() string {
					ctx, output := captureLog()
					_, err := openStorage(ctx, storeOpts)
					Expect(err).NotTo(HaveOccurred())
					return output.String()
				}

				firstOutput := open()
				Expect(firstOutput).To(ContainSubstring("WARNING! Buildah storage " + graphRoot))
				Expect(firstOutput).NotTo(ContainSubstring(rememberedReason))

				secondOutput := open()
				Expect(secondOutput).To(ContainSubstring("WARNING! Buildah storage " + graphRoot))
				// A temp dir on overlayfs is a reason by itself, and the one reported first.
				if !isOnOverlayfs(graphRoot) {
					Expect(secondOutput).To(ContainSubstring(rememberedReason))
				}
			})

			It("should open the storage and stay silent when its flag cannot be understood before the open", func() {
				writeFlag(graphRoot, "")
				ctx, output := captureLog()

				_, err := openStorage(ctx, overlayStoreOptions())
				Expect(err).NotTo(HaveOccurred())

				Expect(output.String()).To(BeEmpty())
			})

			It("should stay silent for a storage which uses another driver", func() {
				writeFlag(driverHome, "true")
				installFuseOverlayfs()
				ctx, output := captureLog()

				store, err := openStorage(ctx, &thirdparty.StoreOptions{RunRoot: runRoot, GraphRoot: graphRoot, GraphDriverName: "vfs"})
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(func() {
					_, err := store.Shutdown(false)
					Expect(err).NotTo(HaveOccurred())
				})

				Expect(output.String()).To(BeEmpty())
			})
		})

		Describe("warnAboutFuseOverlayfs", func() {
			It("should stay silent when the flag of the driver cannot be understood", func() {
				writeFlag(driverHome, "")
				installFuseOverlayfs()
				ctx, output := captureLog()

				warnAboutFuseOverlayfs(ctx, graphRoot, runRoot, false)

				Expect(output.String()).To(BeEmpty())
			})
		})
	})

	Describe("NewNativeStoreOptions", func() {
		var (
			dataHome    string
			graphRoot   string
			driverHome  string
			fuseBinPath string
			probeCalls  int
			probeResult bool
			rereadWaits int
			probe       func(string, string) (bool, error)
			wait        func(time.Duration)
		)

		writeFlag := func(dir, value string) {
			Expect(os.MkdirAll(dir, 0o700)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(dir, ".has-mount-program"), []byte(value), 0o600)).To(Succeed())
		}

		openOverlay := func() (*thirdparty.StoreOptions, error) {
			return newNativeStoreOptions(1000, StorageDriverOverlay, probe, wait)
		}

		BeforeEach(func() {
			dataHome = GinkgoT().TempDir()
			GinkgoT().Setenv("XDG_DATA_HOME", dataHome)
			GinkgoT().Setenv("XDG_RUNTIME_DIR", GinkgoT().TempDir())
			graphRoot = filepath.Join(dataHome, "containers", "storage")
			driverHome = filepath.Join(graphRoot, "overlay")

			fuseOverlayfsDir := GinkgoT().TempDir()
			fuseBinPath = filepath.Join(fuseOverlayfsDir, "fuse-overlayfs")
			Expect(os.Symlink("/bin/sh", fuseBinPath)).To(Succeed())
			GinkgoT().Setenv("PATH", fuseOverlayfsDir)

			probeCalls, probeResult, rereadWaits = 0, true, 0
			probe = func(string, string) (bool, error) {
				probeCalls++
				return probeResult, nil
			}
			wait = func(time.Duration) { rereadWaits++ }
		})

		It("should keep the mount program flag false on a fresh overlay storage under UID 0", func() {
			if os.Geteuid() != 0 {
				Skip("the storage flag is written only under UID 0")
			}

			storeOpts, err := NewNativeStoreOptions(1000, StorageDriverOverlay)
			Expect(err).NotTo(HaveOccurred())
			Expect(storeOpts.GraphRoot).To(Equal(graphRoot))
			Expect(graphRoot).To(BeADirectory())

			flag, err := os.ReadFile(filepath.Join(graphRoot, ".has-mount-program"))
			Expect(err).NotTo(HaveOccurred())
			Expect(string(flag)).To(Equal("false"))
		})

		It("should use native overlay when both flags are false and the probe succeeds", func() {
			writeFlag(graphRoot, "false")
			writeFlag(driverHome, "false")

			storeOpts, err := openOverlay()
			Expect(err).NotTo(HaveOccurred())
			Expect(storeOpts.GraphDriverOptions).To(BeEmpty())
			Expect(probeCalls).To(Equal(1))
		})

		It("should use fuse-overlayfs when the driver flag is false and the native probe fails", func() {
			writeFlag(graphRoot, "false")
			writeFlag(driverHome, "false")
			probeResult = false

			storeOpts, err := openOverlay()
			Expect(err).NotTo(HaveOccurred())
			Expect(storeOpts.GraphDriverOptions).To(ContainElement("overlay.mount_program=" + fuseBinPath))
			Expect(probeCalls).To(Equal(1))
		})

		It("should use fuse-overlayfs when only the driver flag is true", func() {
			writeFlag(graphRoot, "false")
			writeFlag(driverHome, "true")

			storeOpts, err := openOverlay()
			Expect(err).NotTo(HaveOccurred())
			Expect(storeOpts.GraphDriverOptions).To(ContainElement("overlay.mount_program=" + fuseBinPath))
			Expect(probeCalls).To(BeZero())
		})

		It("should fail naming fuse-overlayfs when only the driver flag is true and the binary is missing", func() {
			writeFlag(graphRoot, "false")
			writeFlag(driverHome, "true")
			GinkgoT().Setenv("PATH", GinkgoT().TempDir())

			_, err := openOverlay()
			Expect(err).To(MatchError(ContainSubstring("fuse-overlayfs")))
			Expect(probeCalls).To(BeZero())
		})

		It("should use fuse-overlayfs when the driver flag becomes true after an empty read", func() {
			writeFlag(graphRoot, "false")
			writeFlag(driverHome, "")
			wait = func(time.Duration) {
				rereadWaits++
				writeFlag(driverHome, "true")
			}

			storeOpts, err := openOverlay()
			Expect(err).NotTo(HaveOccurred())
			Expect(storeOpts.GraphDriverOptions).To(ContainElement("overlay.mount_program=" + fuseBinPath))
			Expect(rereadWaits).To(Equal(1))
			Expect(probeCalls).To(BeZero())
		})

		It("should fail with the driver flag path when the flag stays empty", func() {
			writeFlag(graphRoot, "false")
			writeFlag(driverHome, "")

			_, err := openOverlay()
			Expect(err).To(MatchError(ContainSubstring(filepath.Join(driverHome, ".has-mount-program"))))
			Expect(rereadWaits).To(Equal(mountProgramFlagReadAttempts - 1))
			Expect(probeCalls).To(BeZero())
		})

		It("should create the storage directory before the overlay driver checks native OverlayFS", func() {
			storeOpts, err := NewNativeStoreOptions(1000, StorageDriverOverlay)
			Expect(err).NotTo(HaveOccurred())

			Expect(storeOpts.GraphRoot).To(Equal(graphRoot))
			Expect(graphRoot).To(BeADirectory())
		})

		It("should not create the storage directory for the vfs driver", func() {
			storeOpts, err := NewNativeStoreOptions(1000, StorageDriverVFS)
			Expect(err).NotTo(HaveOccurred())

			_, err = os.Stat(storeOpts.GraphRoot)
			Expect(os.IsNotExist(err)).To(BeTrue())
		})
	})
})
