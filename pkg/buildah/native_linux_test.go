package buildah

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	graphdriver "github.com/containers/storage/drivers"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"golang.org/x/sys/unix"

	"github.com/werf/common-go/pkg/util"
	"github.com/werf/logboek"
	"github.com/werf/werf/v2/pkg/buildah/thirdparty"
)

var _ = Describe("buildah", func() {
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
			Expect(stderrBuf.Len()).To(BeZero())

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

	Describe("fuse-overlayfs warning", func() {
		const (
			warningHeader      = "Buildah storage %s uses fuse-overlayfs instead of native OverlayFS, which makes builds slower.\n"
			rootlessReason     = "The pinned version of Storage skips the native OverlayFS check for a process without root privileges."
			rememberedReason   = "The storage was used with fuse-overlayfs before and keeps using it."
			cachedReason       = "The native OverlayFS check failed, in this run or earlier, so the storage was set up with fuse-overlayfs and keeps using it."
			unsupportedReason  = "Native OverlayFS is not supported for the storage directory."
			newStorageAdvice   = " To switch to native OverlayFS, start with a new empty storage in a location which supports it: mount a new empty volume to %s itself, not to its subdirectories."
			newContainerAdvice = " Do it in a new container (on a host, after a reboot): the failed native OverlayFS check is cached in %s and is not repeated until then."
			keepStorageAdvice  = " Images and containers of the current storage are not carried over, so keep it until they are no longer needed."
		)

		var graphRoot, driverHome, runRoot string

		newNonOverlayfsDir := func() string {
			if _, err := os.Stat("/dev/shm"); err != nil {
				Skip("needs /dev/shm, which is not on overlayfs")
			}
			dir, err := os.MkdirTemp("/dev/shm", "werf-buildah-test-")
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { Expect(os.RemoveAll(dir)).To(Succeed()) })

			var stat unix.Statfs_t
			Expect(unix.Statfs(dir, &stat)).To(Succeed())
			if graphdriver.FsMagic(stat.Type) == graphdriver.FsMagicOverlay {
				Skip("/dev/shm is on overlayfs")
			}

			return dir
		}

		BeforeEach(func() {
			graphRoot = newNonOverlayfsDir()
			driverHome = overlayDriverHome(graphRoot)
			Expect(os.Mkdir(driverHome, 0o700)).To(Succeed())
			runRoot = newNonOverlayfsDir()
		})

		writeFlag := func(dir, content string) {
			Expect(os.WriteFile(filepath.Join(dir, mountProgramFlagFileName), []byte(content), 0o600)).To(Succeed())
		}

		installFuseOverlayfs := func() string {
			binDir := GinkgoT().TempDir()
			path := filepath.Join(binDir, "fuse-overlayfs")
			// A symlink, because a script is not executable on a noexec temp dir.
			Expect(os.Symlink("/bin/sh", path)).To(Succeed())
			GinkgoT().Setenv("PATH", binDir)
			return path
		}

		captureLog := func() (context.Context, *bytes.Buffer) {
			output := &bytes.Buffer{}
			return logboek.NewContext(context.Background(), logboek.NewLogger(output, output)), output
		}

		overlayStoreOptions := func(driverOpts ...string) *thirdparty.StoreOptions {
			return &thirdparty.StoreOptions{
				RunRoot:            runRoot,
				GraphRoot:          graphRoot,
				GraphDriverName:    string(StorageDriverOverlay),
				GraphDriverOptions: driverOpts,
			}
		}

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
			Entry("only the graph root is flagged", "true", "", true),
			Entry("only the driver home is flagged", "", "true", true),
			Entry("the driver home is flagged next to a false graph root", "false", "true", true),
			Entry("a flag with a trailing newline", "", "true\n", true),
		)

		DescribeTable("hasMountProgramFlag should reject an unexpected flag",
			func(content string) {
				writeFlag(driverHome, content)

				_, err := hasMountProgramFlag(driverHome)
				Expect(err).To(MatchError(ContainSubstring("unexpected content")))
			},
			Entry("an empty file", ""),
			Entry("neither true nor false", "yes"),
		)

		DescribeTable("getFuseOverlayfsWarning should stay silent without fuse-overlayfs in use",
			func(driverHomeFlag string, driverOpts []string, fuseOverlayfsInstalled bool) {
				if driverHomeFlag != "" {
					writeFlag(driverHome, driverHomeFlag)
				}
				if fuseOverlayfsInstalled {
					installFuseOverlayfs()
				} else {
					GinkgoT().Setenv("PATH", GinkgoT().TempDir())
				}

				warning, err := getFuseOverlayfsWarning(graphRoot, runRoot, driverOpts, mountProgramSnapshot{})
				Expect(err).NotTo(HaveOccurred())
				Expect(warning).To(BeEmpty())
			},
			Entry("native OverlayFS is used", "false", nil, true),
			Entry("the driver has no flag", "", nil, true),
			Entry("fuse-overlayfs is not in PATH", "true", nil, false),
			Entry("an explicit mount program is not fuse-overlayfs", "true", []string{"overlay.mount_program=/bin/sh"}, true),
		)

		DescribeTable("getFuseOverlayfsWarning should name the reason",
			func(before mountProgramSnapshot, cacheFile, reason string, advised bool) {
				writeFlag(driverHome, "true")
				installFuseOverlayfs()

				cachePath := ""
				if cacheFile != "" {
					cachePath = filepath.Join(runRoot, cacheFile)
					Expect(os.MkdirAll(filepath.Dir(cachePath), 0o700)).To(Succeed())
					Expect(os.WriteFile(cachePath, nil, 0o600)).To(Succeed())
				}

				warning, err := getFuseOverlayfsWarning(graphRoot, runRoot, nil, before)
				Expect(err).NotTo(HaveOccurred())

				expected := fmt.Sprintf(warningHeader, graphRoot) + reason
				if advised {
					expected += fmt.Sprintf(newStorageAdvice, graphRoot)
					if cachePath != "" {
						expected += fmt.Sprintf(newContainerAdvice, cachePath)
					}
					expected += keepStorageAdvice
				}
				Expect(warning).To(Equal(expected))
			},
			Entry("the storage was used with fuse-overlayfs before", mountProgramSnapshot{Remembered: true}, "", rememberedReason, true),
			Entry("previous usage is named before a cached failure", mountProgramSnapshot{Remembered: true}, "overlay-false", rememberedReason, true),
			Entry("a failed check cached by werf", mountProgramSnapshot{}, "overlay-false", cachedReason, true),
			Entry("a failed check cached by the driver", mountProgramSnapshot{}, "overlay/overlay-false", cachedReason, true),
			Entry("no known reason gets no advice", mountProgramSnapshot{}, "", unsupportedReason, false),
			Entry("the rootless reason is named without advice", mountProgramSnapshot{Remembered: true, Rootless: true}, "overlay-false", rootlessReason, false),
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

		Describe("openStorage", func() {
			BeforeEach(func() {
				if os.Geteuid() != 0 {
					Skip("the storage library chowns its directories to root")
				}
			})

			It("should stay silent for the vfs driver", func() {
				writeFlag(driverHome, "true")
				installFuseOverlayfs()
				ctx, output := captureLog()

				store, err := openStorage(ctx, &thirdparty.StoreOptions{
					RunRoot:         runRoot,
					GraphRoot:       graphRoot,
					GraphDriverName: string(StorageDriverVFS),
				}, takeMountProgramSnapshot(graphRoot))
				Expect(err).NotTo(HaveOccurred())
				_, err = store.Shutdown(false)
				Expect(err).NotTo(HaveOccurred())

				Expect(output.String()).To(BeEmpty())
			})

			It("should open the storage and stay silent when the flag cannot be understood", func() {
				writeFlag(driverHome, "yes")
				binary := installFuseOverlayfs()
				ctx, output := captureLog()

				store, err := openStorage(ctx, overlayStoreOptions("overlay.mount_program="+binary, "overlay.skip_mount_home=true"), takeMountProgramSnapshot(graphRoot))
				Expect(err).NotTo(HaveOccurred())
				_, err = store.Shutdown(false)
				Expect(err).NotTo(HaveOccurred())

				Expect(output.String()).To(BeEmpty())
			})

			It("should warn on every open of a storage on a non-overlayfs filesystem and name previous usage only from the second open", func() {
				binary := installFuseOverlayfs()
				open := func() string {
					ctx, output := captureLog()
					before := takeMountProgramSnapshot(graphRoot)
					// Running as root would replace the reason under test with the privileges one.
					before.Rootless = false

					store, err := openStorage(ctx, overlayStoreOptions("overlay.mount_program="+binary, "overlay.skip_mount_home=true"), before)
					Expect(err).NotTo(HaveOccurred())
					_, err = store.Shutdown(false)
					Expect(err).NotTo(HaveOccurred())

					return output.String()
				}

				first := open()
				Expect(first).To(ContainSubstring("WARNING! Buildah storage " + graphRoot))
				Expect(first).To(ContainSubstring(unsupportedReason))
				Expect(first).NotTo(ContainSubstring(rememberedReason))

				second := open()
				Expect(second).To(ContainSubstring("WARNING! Buildah storage " + graphRoot))
				Expect(second).To(ContainSubstring(rememberedReason))
			})
		})
	})
})
