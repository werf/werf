package config

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"text/template"
	"time"

	"github.com/Masterminds/sprig/v3"
	"github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/santhosh-tekuri/jsonschema/v6"
	yamlv2 "gopkg.in/yaml.v2"
	"gopkg.in/yaml.v3"

	"github.com/werf/common-go/pkg/util"
	"github.com/werf/werf/v3/pkg/git_repo"
	"github.com/werf/werf/v3/pkg/git_repo/gitdata"
	"github.com/werf/werf/v3/pkg/giterminism_manager"
	"github.com/werf/werf/v3/pkg/true_git"
	"github.com/werf/werf/v3/pkg/werf"
	"github.com/werf/werf/v3/pkg/werf/global_warnings"
	"github.com/werf/werf/v3/test/pkg/utils"
)

const werfSchemaPath = "../../schemas/werf.json"

func compileWerfSchema() *jsonschema.Schema {
	schema, err := jsonschema.NewCompiler().Compile(werfSchemaPath)
	Expect(err).NotTo(HaveOccurred())
	return schema
}

func yamlDocuments(data []byte) []any {
	decoder := yaml.NewDecoder(bytes.NewReader(data))

	var documents []any
	for {
		var document any
		err := decoder.Decode(&document)
		if errors.Is(err, io.EOF) {
			return documents
		}
		Expect(err).NotTo(HaveOccurred())

		if document != nil {
			documents = append(documents, document)
		}
	}
}

func yamlDocument(data string) any {
	documents := yamlDocuments([]byte(data))
	Expect(documents).To(HaveLen(1))
	return documents[0]
}

// parseWerfDocument runs one werf.yaml document through the same raw structs
// and directive conversion that GetWerfConfig applies, dispatching on the key
// splitByMetaAndRawImages dispatches on.
func parseWerfDocument(data string) error {
	parentStack = util.NewStack()
	giterminismManager := NewGiterminismManagerStub(NewLocalGitRepoStub("9d8059842b6fde712c58315ca0ab4713d90761c0"))

	var raw map[string]interface{}
	if err := yamlv2.UnmarshalStrict([]byte(data), &raw); err != nil {
		return err
	}

	document := &doc{Content: []byte(data)}
	switch {
	case isMetaDoc(raw):
		return yamlv2.UnmarshalStrict(document.Content, &rawMeta{doc: document})
	case isImageFromDockerfileDoc(raw):
		image := &rawImageFromDockerfile{doc: document}
		if err := yamlv2.UnmarshalStrict(document.Content, image); err != nil {
			return err
		}
		_, err := image.toImageFromDockerfileDirectives(giterminismManager)
		return err
	case isImageDoc(raw):
		image := &rawStapelImage{doc: document}
		if err := yamlv2.UnmarshalStrict(document.Content, image); err != nil {
			return err
		}
		_, err := image.toStapelImageDirectives(giterminismManager)
		return err
	default:
		return errors.New("cannot recognize config section type")
	}
}

func stapelImageWithGit(gitYaml string) string {
	return "image: image1\nfrom: alpine\nshell:\n  install:\n  - echo install\n  beforeSetup:\n  - echo beforeSetup\n  setup:\n  - echo setup\ngit:\n" + gitYaml
}

func parseStapelImageGitLocals(data string) ([]*GitLocal, error) {
	parentStack = util.NewStack()
	giterminismManager := NewGiterminismManagerStub(NewLocalGitRepoStub("9d8059842b6fde712c58315ca0ab4713d90761c0"))

	document := &doc{Content: []byte(data)}
	image := &rawStapelImage{doc: document}
	if err := yamlv2.UnmarshalStrict(document.Content, image); err != nil {
		return nil, err
	}

	stapelImage, err := image.toStapelImageDirective(giterminismManager, "image1")
	if err != nil {
		return nil, err
	}

	return stapelImage.Git.Local, nil
}

func newProjectRepo(ctx context.Context, files map[string]string) string {
	tmpDir := ginkgo.GinkgoT().TempDir()
	homeDir := ginkgo.GinkgoT().TempDir()
	ginkgo.GinkgoT().Setenv("WERF_TMP_DIR", tmpDir)
	ginkgo.GinkgoT().Setenv("WERF_HOME", homeDir)
	Expect(werf.Init(tmpDir, homeDir)).To(Succeed())
	Expect(true_git.Init(ctx, true_git.Options{})).To(Succeed())
	gitDataManager, err := gitdata.GetHostGitDataManager(ctx)
	Expect(err).NotTo(HaveOccurred())
	oldManager := git_repo.CommonGitDataManager
	ginkgo.DeferCleanup(func() { git_repo.CommonGitDataManager = oldManager })
	Expect(git_repo.Init(gitDataManager)).To(Succeed())

	projectDir := filepath.Join(tmpDir, "project")
	utils.MkdirAll(projectDir)
	utils.RunSucceedCommand(ctx, projectDir, "git", "init", "--initial-branch=main")
	utils.RunSucceedCommand(ctx, projectDir, "git", "config", "user.name", "Test")
	utils.RunSucceedCommand(ctx, projectDir, "git", "config", "user.email", "test@example.com")
	utils.RunSucceedCommand(ctx, projectDir, "git", "config", "commit.gpgsign", "false")

	for name, data := range files {
		utils.WriteFile(filepath.Join(projectDir, name), []byte(data))
	}
	utils.RunSucceedCommand(ctx, projectDir, "git", "add", ".")
	utils.RunSucceedCommand(ctx, projectDir, "git", "commit", "-m", "test state")

	return projectDir
}

func getWerfConfigFromProjectRepo(ctx context.Context, files map[string]string, customWerfConfigRelPath string) (string, *WerfConfig, error) {
	projectDir := newProjectRepo(ctx, files)

	repo, err := git_repo.OpenLocalRepo(ctx, "own", projectDir, git_repo.OpenLocalRepoOptions{})
	Expect(err).NotTo(HaveOccurred())

	giterminismManager, err := giterminism_manager.NewManager(ctx, "", projectDir, repo, utils.GetHeadCommit(ctx, projectDir), giterminism_manager.NewManagerOptions{})
	Expect(err).NotTo(HaveOccurred())

	return GetWerfConfig(ctx, customWerfConfigRelPath, "", "", giterminismManager, WerfConfigOptions{})
}

func nonTemplatedWerfYamlFixtures(root string) []string {
	var fixtures []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if strings.HasPrefix(entry.Name(), ".") && path != root {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.Name() != "werf.yaml" {
			return nil
		}

		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.Contains(string(data), "{{") {
			return nil
		}

		fixtures = append(fixtures, path)
		return nil
	})
	Expect(err).NotTo(HaveOccurred())
	return fixtures
}

type fuzzFiles map[string]string

func (f fuzzFiles) Get(relPath string) string {
	return f[filepath.ToSlash(relPath)]
}

func (f fuzzFiles) Glob(pattern string) map[string]interface{} {
	res := make(map[string]interface{})
	for k, v := range f {
		if matched, err := filepath.Match(pattern, k); err == nil && matched {
			res[k] = v
		}
	}
	return res
}

func (f fuzzFiles) Exists(relPath string) bool {
	_, ok := f[filepath.ToSlash(relPath)]
	return ok
}

func (f fuzzFiles) IsDir(_ string) bool {
	return false
}

var excludedFuzzTemplateFuncs = []string{
	"ago",
	"randInt",
	"shuffle",
	"keys",
	"values",
	"repeat",
	"seq",
	"until",
	"untilStep",
	"bcrypt",
	"htpasswd",
	"genPrivateKey",
	"derivePassword",
	"buildCustomCert",
	"genCA",
	"genCAWithKey",
	"genSelfSignedCert",
	"genSelfSignedCertWithKey",
	"genSignedCert",
	"genSignedCertWithKey",
	"encryptAES",
	"decryptAES",
}

func addWerfConfigFixtureSeeds(f *testing.F, paths ...string) {
	f.Helper()
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			f.Fatalf("read seed fixture %s: %v", p, err)
		}
		f.Add(string(data))
	}
}

func pinWerfConfigFuzzEnv(tb testing.TB) {
	tb.Helper()
	tb.Setenv("WERF_PROJECT_NAME", "")
	tb.Setenv("WERF_FORCE_STAGED_DOCKERFILE", "")
}

func renderWerfConfigTemplateForFuzz(ctx context.Context, rawTemplate string, debug bool) (string, error) {
	giterminismManager := newTestGiterminismManager()
	headTime := time.Unix(1700000000, 0).UTC()

	tmpl := template.New("werfConfig")
	fm := funcMap(ctx, tmpl, giterminismManager, debug)
	hermetic := sprig.HermeticTxtFuncMap()
	for name := range sprig.TxtFuncMap() {
		if _, ok := hermetic[name]; !ok {
			delete(fm, name)
		}
	}
	for _, name := range excludedFuzzTemplateFuncs {
		delete(fm, name)
	}
	fm["env"] = func(_ interface{}, args ...string) (string, error) {
		if len(args) > 1 {
			return "", os.ErrInvalid
		}
		if len(args) == 1 {
			return args[0], nil
		}
		return "", nil
	}
	tmpl.Funcs(fm)

	if _, err := tmpl.Parse(rawTemplate); err != nil {
		return "", err
	}

	templateData := map[string]interface{}{
		"Files": fuzzFiles{
			"version.txt": "1.0.0\n",
		},
		"Env": "production",
		"Commit": map[string]interface{}{
			"Hash": "9d8059842b6fde712c58315ca0ab4713d90761c0",
			"Date": map[string]string{
				"Human": headTime.String(),
				"Unix":  strconv.FormatInt(headTime.Unix(), 10),
			},
		},
	}

	out, err := executeTemplate(tmpl, "werfConfig", templateData)
	if err != nil {
		return "", detailedTemplateError(tmpl, detailedTemplateErrorData{
			templateName: "werfConfig",
		}, debug, err)
	}

	return out, nil
}

func parseRenderedWerfConfigForFuzz(rendered string) (*WerfConfig, error) {
	prevSuppress := global_warnings.SuppressGlobalWarnings
	global_warnings.SuppressGlobalWarnings = true
	defer func() {
		global_warnings.SuppressGlobalWarnings = prevSuppress
	}()

	docs, err := splitByDocs(rendered, "werf.yaml")
	if err != nil {
		return nil, err
	}

	meta, rawStapelImages, rawImagesFromDockerfile, err := splitByMetaAndRawImages(docs)
	if err != nil {
		return nil, err
	}

	if err := newImagePlatformValidator().Validate(rawStapelImages, rawImagesFromDockerfile); err != nil {
		return nil, err
	}

	if meta == nil {
		meta = &Meta{
			ConfigVersion: 1,
			Project:       "fuzz-project",
		}
	}

	return prepareWerfConfig(newTestGiterminismManager(), rawStapelImages, rawImagesFromDockerfile, meta)
}
