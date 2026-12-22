package config

import (
	"fmt"
	"os"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

var _ = Describe("werf.yaml JSON schema", func() {
	var schema *jsonschema.Schema

	BeforeEach(func() {
		schema = compileWerfSchema()
	})

	It("accepts every non-templated werf.yaml in the repository", func() {
		fixtures := nonTemplatedWerfYamlFixtures("../..")
		Expect(fixtures).To(ContainElement("../../stapel/werf.yaml"))

		for _, path := range fixtures {
			data, err := os.ReadFile(path)
			Expect(err).NotTo(HaveOccurred())

			for i, document := range yamlDocuments(data) {
				if err := schema.Validate(document); err != nil {
					Fail(fmt.Sprintf("%s: document %d: %v", path, i, err))
				}
			}
		}
	})

	DescribeTable("accepts a document the parser accepts",
		func(document string) {
			Expect(parseWerfDocument(document)).To(Succeed())
			Expect(schema.Validate(yamlDocument(document))).To(Succeed())
		},
		Entry("compression with an integral numeric level", "image: app\nfrom: scratch\ncompression: {format: zstd, level: 1.0}\n"),
		Entry("compression for all images", `
configVersion: 1
project: app
build:
  compression:
    format: zstd
    level: 19
`),
		Entry("uncompressed layers of a Dockerfile image", `
image: app
dockerfile: Dockerfile
compression:
  format: none
`),
		Entry("gzip level of a stapel image", `
image: app
from: alpine:3.20
compression:
  level: 0
`),
		Entry("bare numbers and booleans where werf reads strings", `
image: app
from: alpine:3.20
cacheVersion: 1
fromCacheVersion: 2
shell:
  installCacheVersion: 3
imageSpec:
  config:
    env: {PORT: 8080, DEBUG: true}
    labels: {version: 1}
    expose: [8080, 443]
    user: 1000
    cmd: [sleep, 3600]
    entrypoint: [/bin/retry, 5]
    volumes: [8080]
    removeVolumes: [8080]
    stopSignal: 9
    healthcheck:
      test: [CMD, curl, --retry, 3, http://localhost/]
  manifest:
    annotations: {com.example.count: 3, com.example.enabled: true}
`),
		Entry("numeric git refs", `
image: app
from: alpine:3.20
git:
- url: https://github.com/werf/werf.git
  branch: 3
  to: /werf-branch
- url: https://github.com/werf/werf.git
  tag: 2
  to: /werf
- url: https://github.com/werf/werf.git
  commit: 1234567
  to: /werf-commit
`),
		Entry("numeric branch in cleanup policy", `
configVersion: 1
project: app
cleanup:
  keepPolicies:
  - references:
      branch: 3
  - references:
      tag: 1.2
`),
		Entry("numeric owner and group in git and import", `
image: app
from: alpine:3.20
git:
- to: /app
  owner: 1000
  group: 1000
import:
- from: builder
  before: install
  add: /bin/app
  owner: 0
  group: 0
`),
		Entry("numeric project and appVersion", `
configVersion: 1
project: 123
deploy:
  helmChartConfig:
    appVersion: 1.2
`),
		Entry("manifest annotations with quoted values and an empty value", `
image: app
dockerfile: Dockerfile
imageSpec:
  manifest:
    annotations:
      org.opencontainers.image.title: "Example application"
      com.example.channel: "pilot"
      com.example.empty: ""
`),
		Entry("empty manifest annotations", `
image: app
from: alpine
imageSpec:
  manifest:
    annotations: {}
`),
	)

	DescribeTable("accepts a document with every directive",
		func(document string) {
			Expect(parseWerfDocument(document)).To(Succeed())
			Expect(schema.Validate(yamlDocument(document))).To(Succeed())
		},
		Entry("meta with every section", `
configVersion: 1
project: app
build:
  cacheVersion: "1"
  platform: [linux/amd64, linux/arm64]
  staged: true
  imageSpec:
    author: me
    clearHistory: true
    config:
      keepEssentialWerfLabels: true
      removeLabels: ["/^io\\.k8s\\..*/"]
      labels:
        team: backend
deploy:
  helmChartDir: .helm
  helmChartConfig:
    appVersion: "1.2.3"
  helmRelease: "[[ project ]]-[[ env ]]"
  helmReleaseSlug: false
  namespace: "[[ project ]]"
  namespaceSlug: true
cleanup:
  disable: false
  disableKubernetesBasedPolicy: true
  disableGitHistoryBasedPolicy: true
  disableBuiltWithinLastNHoursPolicy: true
  keepImagesBuiltWithinLastNHours: 24
  keepPolicies:
  - references:
      branch: /.*/
      limit:
        last: 10
        in: 168h
        operator: Or
    imagesPerReference:
      last: 2
      in: 720h
  - references:
      tag: /v.*/
gitWorktree:
  forceShallowClone: true
  allowUnshallow: false
  allowFetchOriginBranchesAndTags: false
`),
		Entry("dockerfile image with every directive", `
image: [backend, backend-alias]
final: false
dockerfile: Dockerfile
staged: true
cacheVersion: "2"
context: backend
contextAddFiles: [dist]
platform: [linux/amd64]
target: production
args:
  VERSION: "1.0"
  RETRIES: 3
  DEBUG: true
addHost: registry.local:10.0.0.1
network: host
secrets:
- env: GITHUB_TOKEN
- src: ~/.npmrc
- id: api-key
  value: secret
dependencies:
- from: base
  imports:
  - type: ImageName
    targetBuildArg: BASE_IMAGE
imageSpec:
  author: me
  clearHistory: true
  config:
    clearCmd: true
    clearEntrypoint: true
    clearUser: true
    clearWorkingDir: true
    removeLabels: [a, /b.*/]
    removeVolumes: [/data]
    removeEnv: [/^DEBUG_.*/]
    volumes: [/cache]
    labels: {a: b}
    env: {A: b}
    expose: ["8080/tcp"]
    user: app
    cmd: [run]
    entrypoint: [/bin/sh, -c]
    workingDir: /app
    stopSignal: SIGTERM
    healthcheck:
      test: [CMD, curl, -f, http://localhost/]
      interval: 30
      timeout: 5
      startperiod: 10
      retries: 3
`),
		Entry("stapel image with every directive", `
image: app
final: true
cacheVersion: "1"
platform: [linux/amd64]
from: alpine:3.20
fromLatest: true
fromCacheVersion: "1"
network: host
git:
- to: /app
  includePaths: src
  excludePaths: [docs, "*.md"]
  owner: 1000
  group: app
  stageDependencies:
    install: package.json
    beforeSetup: [config/**]
    setup: "*.env"
- url: https://github.com/werf/werf.git
  basicAuth:
    username: 12345
    password:
      value: 1234
  branch: main
  add: /cmd
  to: /werf
- url: https://github.com/werf/werf.git
  tag: v2.0.0
  to: /werf-tag
- url: https://github.com/werf/werf.git
  commit: 0123456789abcdef0123456789abcdef01234567
  to: /werf-commit
shell:
  beforeInstall: apk add curl
  install: [npm ci]
  beforeSetup: []
  setup: [npm run build]
  cacheVersion: "1"
  beforeInstallCacheVersion: "1"
  installCacheVersion: "1"
  beforeSetupCacheVersion: "1"
  setupCacheVersion: "1"
mount:
- from: tmp_dir
  to: /tmp
- from: build_dir
  to: /root/.cache
- fromPath: ~/.npm
  to: /root/.npm
import:
- from: builder
  before: install
  add: /build/app
  to: /usr/local/bin/app
  owner: root
  group: root
  includePaths: [bin]
  excludePaths: [bin/test]
- from: nginx:1.25
  after: setup
  add: /etc/nginx
dependencies:
- from: builder
  after: install
  imports:
  - type: ImageDigest
    targetEnv: BUILDER_DIGEST
secrets:
- env: NPM_TOKEN
- id: 123
  value: 456
imageSpec:
  config:
    cmd: [/usr/local/bin/app]
`),
		Entry("stapel image with deprecated directives", `
image: app
fromImage: base
import:
- image: builder
  before: install
  add: /app
dependencies:
- image: builder
  before: setup
imageSpec:
  config:
    clearWerfLabels: true
`),
	)

	DescribeTable("rejects a document the parser rejects",
		func(document string) {
			Expect(parseWerfDocument(document)).NotTo(Succeed())
			Expect(schema.Validate(yamlDocument(document))).NotTo(Succeed())
		},
		Entry("compression with an empty format", "image: app\nfrom: scratch\ncompression: {format: \"\"}\n"),
		Entry("compression with a null format", "image: app\nfrom: scratch\ncompression: {format: null}\n"),
		Entry("compression with a null level", "image: app\nfrom: scratch\ncompression: {format: none, level: null}\n"),
		Entry("compression with an unknown format", `
image: app
from: alpine:3.20
compression:
  format: lz4
`),
		Entry("compression with a gzip level out of range", `
image: app
dockerfile: Dockerfile
compression:
  level: 10
`),
		Entry("compression with a fractional global level", `
configVersion: 1
project: app
build:
  compression:
    format: zstd
    level: 22.9
`),
		Entry("compression with a fractional image level", `
image: app
from: scratch
compression:
  level: -0.5
`),
		Entry("compression with a zstd level out of range", `
configVersion: 1
project: app
build:
  compression:
    format: zstd
    level: 0
`),
		Entry("compression none with a level", `
image: app
from: alpine:3.20
compression:
  format: none
  level: 1
`),
		Entry("compression with an unknown directive", `
image: app
dockerfile: Dockerfile
compression:
  algorithm: zstd
`),
		Entry("meta without project", `
configVersion: 1
`),
		Entry("meta with unsupported configVersion", `
configVersion: 2
project: app
`),
		Entry("meta with unknown directive", `
configVersion: 1
project: app
unknown: true
`),
		Entry("meta with unknown nested directive", `
configVersion: 1
project: app
deploy:
  helmChart: .helm
`),
		Entry("cleanup keep policy without references", `
configVersion: 1
project: app
cleanup:
  keepPolicies:
  - imagesPerReference:
      last: 1
`),
		Entry("cleanup keep policy with both branch and tag", `
configVersion: 1
project: app
cleanup:
  keepPolicies:
  - references:
      branch: main
      tag: /v.*/
`),
		Entry("cleanup keep policy with empty branch", `
configVersion: 1
project: app
cleanup:
  keepPolicies:
  - references:
      branch: ""
`),
		Entry("cleanup limit with unknown operator", `
configVersion: 1
project: app
cleanup:
  keepPolicies:
  - references:
      branch: main
      limit:
        operator: Xor
`),
		Entry("document that is neither meta nor image", `
from: alpine
`),
		Entry("dockerfile image with stapel directive", `
image: app
dockerfile: Dockerfile
shell:
  install: ls
`),
		Entry("dockerfile image with both contextAddFile and contextAddFiles", `
image: app
dockerfile: Dockerfile
contextAddFile: [a]
contextAddFiles: [b]
`),
		Entry("dockerfile dependency with before", `
image: app
dockerfile: Dockerfile
dependencies:
- from: base
  before: install
`),
		Entry("dockerfile dependency import with targetEnv", `
image: app
dockerfile: Dockerfile
dependencies:
- from: base
  imports:
  - type: ImageName
    targetEnv: BASE
`),
		Entry("dependency import with unknown type", `
image: app
dockerfile: Dockerfile
dependencies:
- from: base
  imports:
  - type: ImageSize
    targetBuildArg: BASE
`),
		Entry("secret with two sources", `
image: app
dockerfile: Dockerfile
secrets:
- env: A
  src: ./a
`),
		Entry("secret value without id", `
image: app
dockerfile: Dockerfile
secrets:
- value: secret
`),
		Entry("secret with empty env", `
image: app
dockerfile: Dockerfile
secrets:
- env: ""
`),
		Entry("dockerfile dependency with empty from", `
image: app
dockerfile: Dockerfile
dependencies:
- from: ""
`),
		Entry("stapel image with empty from", `
image: app
from: ""
`),
		Entry("stapel image with empty fromImage", `
image: app
fromImage: ""
`),
		Entry("stapel image without from", `
image: app
shell:
  install: ls
`),
		Entry("stapel image with both from and fromImage", `
image: app
from: alpine
fromImage: alpine
`),
		Entry("stapel image with dockerfile directive", `
image: app
from: alpine
context: .
`),
		Entry("local git mapping with branch", `
image: app
from: alpine
git:
- to: /app
  branch: main
`),
		Entry("git mapping without to", `
image: app
from: alpine
git:
- add: /src
`),
		Entry("remote git mapping with branch and tag", `
image: app
from: alpine
git:
- url: https://example.com/repo.git
  branch: main
  tag: v1
  to: /app
`),
		Entry("git mapping with relative source", `
image: app
from: alpine
git:
- add: src
  to: /app
`),
		Entry("git mapping with relative destination", `
image: app
from: alpine
git:
- to: app
`),
		Entry("stage dependencies for unknown stage", `
image: app
from: alpine
git:
- to: /app
  stageDependencies:
    beforeInstall: ["*"]
`),
		Entry("shell with unknown stage", `
image: app
from: alpine
shell:
  afterSetup: ls
`),
		Entry("mount with unknown service directory", `
image: app
from: alpine
mount:
- from: home_dir
  to: /root
`),
		Entry("mount with both from and fromPath", `
image: app
from: alpine
mount:
- from: tmp_dir
  fromPath: /tmp
  to: /tmp
`),
		Entry("mount with empty fromPath", `
image: app
from: alpine
mount:
- fromPath: ""
  to: /tmp
`),
		Entry("mount with relative destination", `
image: app
from: alpine
mount:
- from: tmp_dir
  to: tmp
`),
		Entry("import without add", `
image: app
from: alpine
import:
- from: builder
  before: install
`),
		Entry("import without stage", `
image: app
from: alpine
import:
- from: builder
  add: /app
`),
		Entry("import with both before and after", `
image: app
from: alpine
import:
- from: builder
  before: install
  after: install
  add: /app
`),
		Entry("import with unknown stage", `
image: app
from: alpine
import:
- from: builder
  before: beforeInstall
  add: /app
`),
		Entry("import with empty from", `
image: app
from: alpine
import:
- from: ""
  before: install
  add: /app
`),
		Entry("import with relative source", `
image: app
from: alpine
import:
- from: builder
  before: install
  add: app
`),
		Entry("import with relative destination", `
image: app
from: alpine
import:
- from: builder
  before: install
  add: /app
  to: app
`),
		Entry("stapel dependency with empty image", `
image: app
from: alpine
dependencies:
- image: ""
  after: install
`),
		Entry("stapel dependency without stage", `
image: app
from: alpine
dependencies:
- from: builder
`),
		Entry("stapel dependency import with targetBuildArg", `
image: app
from: alpine
dependencies:
- from: builder
  after: install
  imports:
  - type: ImageName
    targetBuildArg: BUILDER
`),
		Entry("dockerfile dependency import with empty targetBuildArg", `
image: app
dockerfile: Dockerfile
dependencies:
- from: builder
  imports:
  - type: ImageName
    targetBuildArg: ""
`),
		Entry("stapel dependency import with empty targetEnv", `
image: app
from: alpine
dependencies:
- from: builder
  after: install
  imports:
  - type: ImageName
    targetEnv: ""
`),
		Entry("imageSpec with unknown config directive", `
image: app
from: alpine
imageSpec:
  config:
    healthcheck:
      startPeriod: 10
`),
		Entry("global imageSpec with per-image directive", `
configVersion: 1
project: app
build:
  imageSpec:
    config:
      cmd: [run]
`),
		Entry("global imageSpec with manifest annotations", `
configVersion: 1
project: app
build:
  imageSpec:
    manifest:
      annotations:
        com.example.channel: "pilot"
`),
		Entry("manifest annotation with a list", `
image: app
from: alpine
imageSpec:
  manifest:
    annotations:
      com.example.items: [a, b]
`),
		Entry("manifest annotation with a nested map", `
image: app
from: alpine
imageSpec:
  manifest:
    annotations:
      com.example.nested: {key: value}
`),
		Entry("manifest with unknown directive", `
image: app
from: alpine
imageSpec:
  manifest:
    labels: {a: b}
`),
	)

	DescribeTable("rejects a useless document the parser silently ignores",
		func(document string) {
			Expect(parseWerfDocument(document)).To(Succeed())
			Expect(schema.Validate(yamlDocument(document))).NotTo(Succeed())
		},
		Entry("dockerfile image without image name", `
dockerfile: Dockerfile
`),
		Entry("dockerfile image with empty image list", `
image: []
dockerfile: Dockerfile
`),
		Entry("git mapping password with two sources", `
image: app
from: alpine
git:
- url: https://example.com/repo.git
  to: /app
  basicAuth:
    password:
      env: A
      value: b
`),
		Entry("git mapping password with empty source", `
image: app
from: alpine
git:
- url: https://example.com/repo.git
  to: /app
  basicAuth:
    password:
      env: ""
`),
	)
})
