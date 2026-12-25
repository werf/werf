package build

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"

	"github.com/werf/lockgate/pkg/distributed_locker"
	"github.com/werf/lockgate/pkg/distributed_locker/optimistic_locking_store"
	buildImage "github.com/werf/werf/v3/pkg/build/image"
	"github.com/werf/werf/v3/pkg/build/stage"
	"github.com/werf/werf/v3/pkg/config"
	"github.com/werf/werf/v3/pkg/container_backend"
	"github.com/werf/werf/v3/pkg/container_backend/stage_builder"
	"github.com/werf/werf/v3/pkg/docker_registry"
	"github.com/werf/werf/v3/pkg/giterminism_manager"
	imagePkg "github.com/werf/werf/v3/pkg/image"
	"github.com/werf/werf/v3/pkg/opstats"
	"github.com/werf/werf/v3/pkg/storage"
	"github.com/werf/werf/v3/pkg/storage/manager"
	"github.com/werf/werf/v3/pkg/storage/synchronization/lock_manager"
)

// newFinalRepoBuildPhase serves the primary repository and two more through in-memory registries.
// A non-nil wrapPrimary wraps the handler of the primary one.
func newFinalRepoBuildPhase(ctx context.Context, wrapPrimary func(http.Handler) http.Handler) (*BuildPhase, *manager.StorageManager) {
	var storages []storage.StagesStorage
	for i := range 3 {
		handler := registry.New()
		if i == 0 && wrapPrimary != nil {
			handler = wrapPrimary(handler)
		}
		server := httptest.NewServer(handler)
		ginkgo.DeferCleanup(server.Close)
		address := strings.TrimPrefix(server.URL, "http://") + "/project"
		client, err := docker_registry.NewDockerRegistry(ctx, address, docker_registry.DefaultImplementationName, docker_registry.DockerRegistryOptions{InsecureRegistry: true})
		gomega.Expect(err).To(gomega.Succeed())
		storages = append(storages, storage.NewRepoStagesStorage(&storage.NewRepoStagesStorageOptions{RepoAddress: address, DockerRegistry: client}))
	}
	storageManager := &manager.StorageManager{
		ProjectName:            "project",
		StagesStorage:          storages[0].(*storage.RepoStagesStorage),
		FinalStagesStorageList: storages[1:],
	}
	phase := newTestBuildPhase(storageManager, []string{"app"})
	phase.Conveyor.werfConfig = &config.WerfConfig{Meta: &config.Meta{Project: "project"}}
	phase.Conveyor.ParallelTasksLimit = 2
	phase.SkipAddManagedImagesRecords = true
	phase.SkipImageMetadataPublication = true
	phase.CustomTagFuncList = []imagePkg.CustomTagFunc{func(_, _ string) string { return "release" }}
	return phase, storageManager
}

func publishFinalRepoTestImage(ctx context.Context, storageManager *manager.StorageManager, architecture string, stageID imagePkg.StageID) *buildImage.Image {
	img, err := buildImage.NewImage(ctx, "linux/"+architecture, "app", buildImage.NoBaseImage, buildImage.ImageOptions{IsFinal: true, UseCustomTag: true})
	gomega.Expect(err).To(gomega.Succeed())
	img.ForceTargetPlatformLogging = true
	pushTestStageImage(ctx, storageManager.StagesStorage.ConstructStageImageName(storageManager.ProjectName, stageID.Digest, stageID.CreationTs), architecture)
	desc, err := storageManager.StagesStorage.GetStageDesc(ctx, storageManager.ProjectName, stageID)
	gomega.Expect(err).To(gomega.Succeed())
	img.SetContentTagDesc(desc)
	anchor := stage.NewBaseStage(stage.ImageSpec, &stage.BaseStageOptions{ImageName: img.Name})
	anchor.SetContentAnchor(true)
	anchor.SetStageImage(&stage.StageImage{Image: &exportLegacyImageStub{stageDesc: desc}})
	img.SetStages([]stage.Interface{anchor})
	return img
}

func pushTestStageImage(ctx context.Context, reference, architecture string) {
	containerImage, err := mutate.ConfigFile(empty.Image, &v1.ConfigFile{OS: "linux", Architecture: architecture})
	gomega.Expect(err).To(gomega.Succeed())
	tag, err := name.NewTag(reference)
	gomega.Expect(err).To(gomega.Succeed())
	gomega.Expect(remote.Write(tag, containerImage, remote.WithContext(ctx))).To(gomega.Succeed())
}

func newImage(name string, baseImageType buildImage.BaseImageType, opts buildImage.ImageOptions) *buildImage.Image {
	img, err := buildImage.NewImage(context.Background(), "linux/amd64", name, baseImageType, opts)
	gomega.Expect(err).To(gomega.Succeed())
	return img
}

func writeBuildReport(records ...ReportImageRecord) string {
	report := NewImagesReport()
	for _, record := range records {
		report.SetImageRecord(record.WerfImageName, record)
	}

	data, err := report.ToJsonData()
	gomega.Expect(err).To(gomega.Succeed())

	path := filepath.Join(ginkgo.GinkgoT().TempDir(), "report.json")
	gomega.Expect(os.WriteFile(path, data, 0o644)).To(gomega.Succeed())

	return path
}

func newReportPhase(reportPath string) *BuildPhase {
	return NewBuildPhase(nil, BuildPhaseOptions{BuildOptions: BuildOptions{ReportPath: reportPath, ReportFormat: ReportJSON}})
}

type operationsReport struct {
	Operations      map[string]ReportOperationRecord
	CacheOperations map[string]map[string]ReportCacheOperationRecord
	StageCache      map[string]int
	RegistryCache   map[string]int
	Recovery        map[string]int
}

func decodeOperationsReport(data []byte) operationsReport {
	var decoded operationsReport
	gomega.Expect(json.Unmarshal(data, &decoded)).To(gomega.Succeed())
	return decoded
}

func readOperationsReport(path string) operationsReport {
	data, err := os.ReadFile(path)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	return decodeOperationsReport(data)
}

type contentDependenciesStub struct {
	*stage.BaseStage
	deps string
	err  error
}

var _ stage.Interface = (*contentDependenciesStub)(nil)

func newContentDependenciesStub(name stage.StageName, deps string) *contentDependenciesStub {
	return &contentDependenciesStub{BaseStage: stage.NewBaseStage(name, &stage.BaseStageOptions{}), deps: deps}
}

func (s *contentDependenciesStub) GetContentDependencies(_ context.Context, _ stage.Conveyor, _ container_backend.BuildContextArchiver) (string, error) {
	return s.deps, s.err
}

var _ storage.PrimaryStagesStorage = (*anchorPrimaryStagesStorage)(nil)

type anchorPrimaryStagesStorage struct {
	storage.PrimaryStagesStorage
}

func (m *anchorLookupStorageManager) GetStagesStorage() storage.PrimaryStagesStorage {
	return m.primaryStagesStorage
}

var _ storage.PrimaryStagesStorage = (*exportStagesStorageStub)(nil)

type exportStagesStorageStub struct {
	storage.PrimaryStagesStorage
	address       string
	exported      map[string]*imagePkg.StageDesc
	exportOptions storage.ExportStageOptions
}

func newExportStagesStorageStub(address string) *exportStagesStorageStub {
	return &exportStagesStorageStub{address: address, exported: map[string]*imagePkg.StageDesc{}}
}

func (s *exportStagesStorageStub) Address() string {
	return s.address
}

func (s *exportStagesStorageStub) ExportStage(_ context.Context, stageDesc *imagePkg.StageDesc, destinationReference string, opts storage.ExportStageOptions) error {
	s.exported[destinationReference] = stageDesc
	s.exportOptions = opts
	return nil
}

var _ manager.StorageManagerInterface = (*exportStorageManager)(nil)

type exportStorageManager struct {
	manager.StorageManagerInterface
	stagesStorage      storage.PrimaryStagesStorage
	finalStagesStorage storage.StagesStorage
	finalStageDesc     *imagePkg.StageDesc
	copyOptions        manager.CopyStageIntoStorageOptions
}

func (m *exportStorageManager) GetStagesStorage() storage.PrimaryStagesStorage {
	return m.stagesStorage
}

func (m *exportStorageManager) GetFinalStagesStorage() storage.StagesStorage {
	return m.finalStagesStorage
}

func (m *exportStorageManager) GetFinalStagesStorageList(context.Context) []storage.StagesStorage {
	if m.finalStagesStorage == nil {
		return nil
	}
	return []storage.StagesStorage{m.finalStagesStorage}
}

func (m *exportStorageManager) CopyStageIntoFinalStorage(_ context.Context, _ imagePkg.StageID, _ storage.StagesStorage, opts manager.CopyStageIntoStorageOptions) (*imagePkg.StageDesc, error) {
	m.copyOptions = opts
	return m.finalStageDesc, nil
}

var _ container_backend.LegacyImageInterface = (*exportLegacyImageStub)(nil)

type exportLegacyImageStub struct {
	container_backend.LegacyImageInterface
	stageDesc *imagePkg.StageDesc
}

func (i *exportLegacyImageStub) GetStageDesc() *imagePkg.StageDesc {
	return i.stageDesc
}

type introspectPipelineRecord struct {
	processedStages []string
	introspected    []string
}

var _ container_backend.LegacyImageInterface = (*introspectImageStub)(nil)

type introspectImageStub struct {
	container_backend.LegacyImageInterface
	name      string
	stageDesc *imagePkg.StageDesc
	record    *introspectPipelineRecord
}

func (i *introspectImageStub) Name() string              { return i.name }
func (i *introspectImageStub) GetTargetPlatform() string { return "linux/amd64" }

func (i *introspectImageStub) SetStageDesc(desc *imagePkg.StageDesc) { i.stageDesc = desc }
func (i *introspectImageStub) GetStageDesc() *imagePkg.StageDesc     { return i.stageDesc }

func (i *introspectImageStub) Introspect(_ context.Context) error {
	i.record.introspected = append(i.record.introspected, i.name)
	return nil
}

var _ stage.Interface = (*introspectStageStub)(nil)

type introspectStageStub struct {
	*stage.BaseStage
	record *introspectPipelineRecord
}

func newIntrospectStageStub(name stage.StageName, imageName string, isContentAnchor bool, record *introspectPipelineRecord) *introspectStageStub {
	base := stage.NewBaseStage(name, &stage.BaseStageOptions{ImageName: imageName})
	base.SetContentAnchor(isContentAnchor)
	return &introspectStageStub{BaseStage: base, record: record}
}

func (s *introspectStageStub) HasPrevStage() bool { return false }

func (s *introspectStageStub) GetDependencies(_ context.Context, _ stage.Conveyor, _ container_backend.ContainerBackend, _, _ *stage.StageImage, _ container_backend.BuildContextArchiver) (string, error) {
	return "", nil
}

func (s *introspectStageStub) IsEmpty(_ context.Context, _ stage.Conveyor, _ *stage.StageImage) (bool, error) {
	s.record.processedStages = append(s.record.processedStages, string(s.Name()))
	return false, nil
}

func newIntrospectStageDesc(name string) *imagePkg.StageDesc {
	return &imagePkg.StageDesc{
		StageID: imagePkg.NewStageID("digest", 1),
		Info: &imagePkg.Info{
			Name:   name,
			Labels: map[string]string{imagePkg.WerfStageContentDigestLabel: "content"},
		},
	}
}

func (m *anchorLookupStorageManager) GetStageDescSetByDigestFromStagesStorageCached(_ context.Context, _, _ string, _ int64, stagesStorage storage.StagesStorage) (imagePkg.StageDescSet, error) {
	m.mutex.Lock()
	defer m.mutex.Unlock()

	if stagesStorage == m.secondaryStagesStorage {
		m.cachedSecondaryLookups++
		return m.inSecondary, nil
	}

	m.cachedPrimaryLookups++
	return m.inPrimary, nil
}

type publicationStorage struct {
	storage.PrimaryStagesStorage
	mutex          sync.Mutex
	desc           *imagePkg.StageDesc
	writes         int
	writeErr       error
	descriptionErr error
}

var _ storage.PrimaryStagesStorage = (*publicationStorage)(nil)

func (s *publicationStorage) String() string { return "publication-test" }
func (s *publicationStorage) StoreImage(_ context.Context, img container_backend.LegacyImageInterface) error {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	if s.writeErr != nil {
		return s.writeErr
	}
	s.writes++
	s.desc = &imagePkg.StageDesc{StageID: imagePkg.NewStageID("shared-digest", 100), Info: &imagePkg.Info{Name: img.Name(), Labels: map[string]string{imagePkg.WerfStageContentDigestLabel: "winner-content"}}}
	return nil
}

func (s *publicationStorage) GetStageDesc(_ context.Context, _ string, _ imagePkg.StageID) (*imagePkg.StageDesc, error) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	return s.desc, s.descriptionErr
}

type publicationStorageManager struct {
	manager.StorageManagerInterface
	primary        *publicationStorage
	lookups        atomic.Int32
	lookupStarted  chan struct{}
	continueLookup chan struct{}
	lookupErr      error
	selectionErr   error
	cacheErr       error
	parentTs       int64
	secondary      *publicationStorage
	secondaryDesc  *imagePkg.StageDesc
	fetchErr       error
	copies         atomic.Int32
}

var _ manager.StorageManagerInterface = (*publicationStorageManager)(nil)

func (m *publicationStorageManager) GetStagesStorage() storage.PrimaryStagesStorage { return m.primary }
func (m *publicationStorageManager) GetStageDescSetByDigest(_ context.Context, _, _ string, parentTs int64) (imagePkg.StageDescSet, error) {
	m.parentTs = parentTs
	m.lookups.Add(1)
	m.primary.mutex.Lock()
	set := imagePkg.NewStageDescSet()
	if m.primary.desc != nil && m.primary.desc.StageID.CreationTs >= parentTs {
		set = imagePkg.NewStageDescSet(m.primary.desc)
	}
	m.primary.mutex.Unlock()
	if m.lookupStarted != nil {
		close(m.lookupStarted)
		<-m.continueLookup
	}
	return set, m.lookupErr
}

func (m *publicationStorageManager) SelectSuitableStageDesc(ctx context.Context, c stage.Conveyor, stg stage.Interface, set imagePkg.StageDescSet) (*imagePkg.StageDesc, error) {
	if m.selectionErr != nil {
		return nil, m.selectionErr
	}
	return stg.SelectSuitableStageDesc(ctx, c, set)
}

func (m *publicationStorageManager) GenerateStageDescCreationTs(_ string, _ imagePkg.StageDescSet) (string, int64) {
	return "repo:shared-digest-100", 100
}
func (m *publicationStorageManager) GetCacheStagesStorageList() []storage.StagesStorage { return nil }
func (m *publicationStorageManager) CopyStageIntoCacheStorages(_ context.Context, _ imagePkg.StageID, _ []storage.StagesStorage, _ manager.CopyStageIntoStorageOptions) error {
	return m.cacheErr
}

type publicationStage struct{ *stage.BaseStage }

var _ stage.Interface = (*publicationStage)(nil)

func (s *publicationStage) IsBuildable() bool { return false }

type publicationImage struct{ *introspectImageStub }

var _ container_backend.LegacyImageInterface = (*publicationImage)(nil)

func (i *publicationImage) SetName(name string) { i.name = name }

func newLocalBaseImage(ctx context.Context, phase *BuildPhase, backend container_backend.ContainerBackend, ref, digest string) *buildImage.Image {
	phase.Conveyor.ContainerBackend = backend
	phase.Conveyor.baseImagesRepoIdsCache = map[string]string{ref: "known/" + digest}
	img, err := buildImage.NewImage(ctx, "linux/arm64", "app", buildImage.ImageFromRegistryAsBaseImage, buildImage.ImageOptions{
		CommonImageOptions: buildImage.CommonImageOptions{Conveyor: phase.Conveyor, ContainerBackend: backend},
		BaseImageReference: ref,
	})
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	gomega.Expect(img.SetupBaseImage(ctx, phase.Conveyor.StorageManager, manager.StorageOptions{})).To(gomega.Succeed())
	return img
}

func newPublicationPhase(ctx context.Context, m *publicationStorageManager, address string, anchor bool, parentTs int64) (*BuildPhase, *buildImage.Image, stage.Interface) {
	phase := newTestBuildPhase(m, nil)
	phase.Conveyor.werfConfig = &config.WerfConfig{Meta: &config.Meta{Project: "publication-project"}}
	var err error
	phase.Conveyor.StorageLockManager, err = lock_manager.NewHttp(ctx, address, "shared-client-id")
	gomega.Expect(err).To(gomega.Succeed())
	phase.StagesIterator = NewStagesIterator(phase.Conveyor)
	img := newTestImage("app", true)
	img.Conveyor = phase.Conveyor
	img.ForceTargetPlatformLogging = true
	stg := &publicationStage{BaseStage: stage.NewBaseStage(stage.Setup, &stage.BaseStageOptions{ImageName: "app"})}
	stg.SetContentAnchor(anchor)
	stg.SetDigest("shared-digest")
	stg.SetContentDigest("loser-content")
	stg.SetStageImage(&stage.StageImage{Image: &publicationImage{introspectImageStub: &introspectImageStub{name: "temporary", record: &introspectPipelineRecord{}}}})
	phase.Conveyor.SetStageImage(&stage.StageImage{Image: &publicationImage{introspectImageStub: &introspectImageStub{name: "repo:shared-digest-100"}}})
	phase.Conveyor.SetStageImage(&stage.StageImage{Image: &publicationImage{introspectImageStub: &introspectImageStub{name: "repo:alternate"}}})
	parent := stage.NewBaseStage(stage.Install, &stage.BaseStageOptions{})
	parent.SetDigest(fmt.Sprintf("different-parent-%d", parentTs))
	parent.SetStageImage(&stage.StageImage{Image: &publicationImage{introspectImageStub: &introspectImageStub{name: "parent", stageDesc: &imagePkg.StageDesc{StageID: imagePkg.NewStageID(parent.GetDigest(), parentTs), Info: &imagePkg.Info{}}}}})
	phase.StagesIterator.PrevNonEmptyStage = parent
	phase.StagesIterator.PrevBuiltStage = parent
	return phase, img, stg
}

func newPublicationLockServer() (*httptest.Server, <-chan struct{}) {
	backend := distributed_locker.NewOptimisticLockingStorageBasedBackend(optimistic_locking_store.NewInMemoryStore())
	handler := http.StripPrefix("/shared-client-id/locker", distributed_locker.NewHttpBackendHandler(backend))
	attempts := make(chan struct{}, 16)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r)
		if r.URL.Path == "/shared-client-id/locker/acquire" {
			attempts <- struct{}{}
		}
	}))
	ginkgo.DeferCleanup(srv.Close)
	return srv, attempts
}

func (m *publicationStorageManager) GetSecondaryStagesStorageList() []storage.StagesStorage {
	return []storage.StagesStorage{m.secondary}
}

func (m *publicationStorageManager) GetStageDescSetByDigestFromStagesStorageCached(_ context.Context, _, _ string, _ int64, _ storage.StagesStorage) (imagePkg.StageDescSet, error) {
	if m.secondaryDesc == nil {
		return imagePkg.NewStageDescSet(), nil
	}
	return imagePkg.NewStageDescSet(m.secondaryDesc), nil
}

func (m *publicationStorageManager) FetchStage(_ context.Context, _ container_backend.ContainerBackend, _ stage.Interface) (manager.FetchStageInfo, error) {
	return manager.FetchStageInfo{BaseImageSource: BaseImageSourceTypeRepo}, m.fetchErr
}

func (m *publicationStorageManager) CopySuitableStageDescByDigest(_ context.Context, desc *imagePkg.StageDesc, _, _ storage.StagesStorage, _ container_backend.ContainerBackend, _ string, _ imagePkg.LayerCompression) (*imagePkg.StageDesc, error) {
	m.copies.Add(1)
	m.primary.mutex.Lock()
	defer m.primary.mutex.Unlock()
	m.primary.writes++
	m.primary.desc = desc
	return desc, nil
}

func (m *publicationStorageManager) GetStageDescSetByDigestWithCache(_ context.Context, _, _ string, _ int64) (imagePkg.StageDescSet, error) {
	m.lookups.Add(1)
	if m.lookupStarted != nil {
		close(m.lookupStarted)
		<-m.continueLookup
	}
	return imagePkg.NewStageDescSet(), nil
}

type requireLookupStorageManager struct{ *publicationStorageManager }

var _ manager.StorageManagerInterface = (*requireLookupStorageManager)(nil)

func (m *requireLookupStorageManager) GetStageDescSetByDigestWithCache(ctx context.Context, name, digest string, parentTs int64) (imagePkg.StageDescSet, error) {
	return m.GetStageDescSetByDigest(ctx, name, digest, parentTs)
}

var _ giterminism_manager.Interface = (*checkModeGiterminismManager)(nil)

type checkModeGiterminismManager struct {
	giterminism_manager.Interface
}

func (m *checkModeGiterminismManager) HeadCommit(_ context.Context) string { return "headcommit" }

var _ manager.StorageManagerInterface = (*checkModeStorageManager)(nil)

type checkModeStorageManager struct {
	manager.StorageManagerInterface
	stagesStorage *checkModeStorage
}

func (m *checkModeStorageManager) GetStagesStorage() storage.PrimaryStagesStorage {
	return m.stagesStorage
}

func (m *checkModeStorageManager) GetMetaStorage() storage.PrimaryStagesStorage {
	return m.stagesStorage
}

func (m *checkModeStorageManager) GetFinalStagesStorage() storage.StagesStorage { return nil }

func (m *checkModeStorageManager) GetFinalStagesStorageList(context.Context) []storage.StagesStorage {
	return nil
}

var _ storage.PrimaryStagesStorage = (*checkModeStorage)(nil)

type checkModeStorage struct {
	storage.PrimaryStagesStorage
	desc                  *imagePkg.StageDesc
	writes                []string
	customTagErr          error
	postMultiplatformOpts storage.PostMultiplatformImageOptions
}

func (s *checkModeStorage) String() string { return "check-mode-test" }

func (s *checkModeStorage) ConstructStageImageName(projectName, digest string, creationTs int64) string {
	return projectName + ":" + digest
}

func (s *checkModeStorage) GetStageDesc(_ context.Context, _ string, _ imagePkg.StageID) (*imagePkg.StageDesc, error) {
	if s.desc == nil {
		return nil, storage.ErrStageNotFound
	}
	return s.desc, nil
}

func (s *checkModeStorage) IsManagedImageExist(_ context.Context, _, _ string, _ ...storage.Option) (bool, error) {
	return false, nil
}

func (s *checkModeStorage) IsImageMetadataExist(_ context.Context, _, _, _, _ string, _ ...storage.Option) (bool, error) {
	return false, nil
}

func (s *checkModeStorage) CheckStageCustomTag(_ context.Context, _ *imagePkg.StageDesc, _ string) error {
	return s.customTagErr
}

func (s *checkModeStorage) AddManagedImage(_ context.Context, _, _ string) error {
	s.writes = append(s.writes, "AddManagedImage")
	return nil
}

func (s *checkModeStorage) PutImageMetadata(_ context.Context, _, _, _, _ string) error {
	s.writes = append(s.writes, "PutImageMetadata")
	return nil
}

func (s *checkModeStorage) PostMultiplatformImage(_ context.Context, _, _ string, _ []*imagePkg.Info, _ []string, opts storage.PostMultiplatformImageOptions) error {
	s.writes = append(s.writes, "PostMultiplatformImage")
	s.postMultiplatformOpts = opts
	return nil
}

func (s *checkModeStorage) AddStageCustomTag(_ context.Context, _ *imagePkg.StageDesc, _ string) error {
	s.writes = append(s.writes, "AddStageCustomTag")
	return nil
}

func (s *checkModeStorage) RegisterStageCustomTag(_ context.Context, _ string, _ *imagePkg.StageDesc, _ string) error {
	s.writes = append(s.writes, "RegisterStageCustomTag")
	return nil
}

type buildableStage struct{ *publicationStage }

var _ stage.Interface = (*buildableStage)(nil)

func (s *buildableStage) IsBuildable() bool { return true }

// reportedStage goes through the whole onImageStage path: it is buildable, needs no stapel
// machinery and installs a builder stub on every stage image the phase creates for it.
type reportedStage struct {
	*buildableStage
	buildErr error
}

var _ stage.Interface = (*reportedStage)(nil)

func (s *reportedStage) IsStapelStage() bool { return false }

func (s *reportedStage) HasPrevStage() bool { return false }

func (s *reportedStage) GetDependencies(_ context.Context, _ stage.Conveyor, _ container_backend.ContainerBackend, _, _ *stage.StageImage, _ container_backend.BuildContextArchiver) (string, error) {
	return "stage-dependencies", nil
}

func (s *reportedStage) PrepareImage(_ context.Context, _ stage.Conveyor, _ container_backend.ContainerBackend, _, _ *stage.StageImage, _ container_backend.BuildContextArchiver) error {
	return nil
}

func (s *reportedStage) SetStageImage(stageImage *stage.StageImage) {
	stageImage.Builder = &stageBuilderStub{
		StageBuilder: stage_builder.NewStageBuilder(nil, "base", stageImage.Image),
		buildErr:     s.buildErr,
	}
	s.buildableStage.SetStageImage(stageImage)
}

type stageBuilderStub struct {
	*stage_builder.StageBuilder
	builds   int
	buildErr error
}

var _ stage_builder.StageBuilderInterface = (*stageBuilderStub)(nil)

func (b *stageBuilderStub) Build(_ context.Context, _ container_backend.BuildOptions) error {
	b.builds++
	return b.buildErr
}

func errorOf(_ bool, err error) error { return err }

func eventCounts(collector *opstats.Collector) map[opstats.Event]int {
	counts := make(map[opstats.Event]int)
	for _, e := range collector.EventSummary() {
		counts[e.Event] = e.Count
	}
	return counts
}

type finalPublicationStorageManager struct {
	*manager.StorageManager
	started       atomic.Int32
	active        atomic.Int32
	maximum       atomic.Int32
	mutex         sync.Mutex
	copied        []string
	release       <-chan struct{}
	blockedCopies map[string]bool
	copyErr       error
}

var _ manager.StorageManagerInterface = (*finalPublicationStorageManager)(nil)

func (m *finalPublicationStorageManager) CopyStageIntoFinalStorage(ctx context.Context, id imagePkg.StageID, destination storage.StagesStorage, _ manager.CopyStageIntoStorageOptions) (*imagePkg.StageDesc, error) {
	m.started.Add(1)
	active := m.active.Add(1)
	defer m.active.Add(-1)
	for old := m.maximum.Load(); active > old; old = m.maximum.Load() {
		if m.maximum.CompareAndSwap(old, active) {
			break
		}
	}
	if m.blockedCopies == nil || m.blockedCopies[destination.Address()+":"+id.String()] {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-m.release:
		}
	}
	if m.copyErr != nil {
		return nil, m.copyErr
	}
	m.mutex.Lock()
	m.copied = append(m.copied, destination.Address()+":"+id.String())
	m.mutex.Unlock()
	return &imagePkg.StageDesc{
		StageID: imagePkg.NewStageID(id.Digest, id.CreationTs),
		Info: &imagePkg.Info{
			Name:       destination.Address() + ":" + id.String(),
			Repository: destination.Address(),
			Tag:        id.String(),
		},
	}, nil
}

func newFinalPublicationTestPhase(imageCount, repoCount int, limit int64, release <-chan struct{}) (*BuildPhase, *finalPublicationStorageManager, []string) {
	storageManager := &finalPublicationStorageManager{
		StorageManager: &manager.StorageManager{
			ProjectName:   "project",
			StagesStorage: &storage.LocalStagesStorage{},
		},
		release: release,
	}
	var names []string
	for n := range imageCount {
		names = append(names, fmt.Sprintf("app-%d", n))
	}
	for n := range repoCount {
		storageManager.FinalStagesStorageList = append(storageManager.FinalStagesStorageList, storage.NewRepoStagesStorage(&storage.NewRepoStagesStorageOptions{RepoAddress: fmt.Sprintf("final-%d", n)}))
	}
	phase := newTestBuildPhase(storageManager, names)
	phase.ImagesReport = NewImagesReport()
	phase.Conveyor.ParallelTasksLimit = limit
	phase.Conveyor.werfConfig = config.NewWerfConfig(&config.Meta{Project: "project"}, []config.ImageInterface{})
	phase.Conveyor.werfConfig.Meta.Build.Platform = []string{"linux/amd64"}
	var expectedCopies []string
	for n, name := range names {
		img := newTestImage(name, true)
		img.AnchorReused = true
		img.ForceTargetPlatformLogging = true
		id := imagePkg.NewStageID(fmt.Sprintf("%056x", n+1), 1)
		img.SetContentTagDesc(&imagePkg.StageDesc{StageID: id, Info: &imagePkg.Info{Repository: "primary", Name: "primary:" + id.String(), Tag: id.String()}})
		img.SetStages([]stage.Interface{stage.NewBaseStage(stage.ImageSpec, &stage.BaseStageOptions{ImageName: name})})
		phase.Conveyor.imagesTree.AppendImageForTests(img)
		for _, destination := range storageManager.FinalStagesStorageList {
			expectedCopies = append(expectedCopies, destination.Address()+":"+id.String())
		}
	}
	return phase, storageManager, expectedCopies
}

func (m *publicationStorageManager) GetStageDescSetByDigestFromStagesStorageWithCache(ctx context.Context, name, digest string, parentTs int64, stagesStorage storage.StagesStorage) (imagePkg.StageDescSet, error) {
	return m.GetStageDescSetByDigestFromStagesStorageCached(ctx, name, digest, parentTs, stagesStorage)
}

type secondaryLookupStorageManager struct {
	*publicationStorageManager
	lookup    *manager.StorageManager
	secondary storage.StagesStorage
}

var _ manager.StorageManagerInterface = (*secondaryLookupStorageManager)(nil)

func (m *secondaryLookupStorageManager) GetSecondaryStagesStorageList() []storage.StagesStorage {
	return []storage.StagesStorage{m.secondary}
}

func (m *secondaryLookupStorageManager) GetStageDescSetByDigestFromStagesStorageCached(ctx context.Context, name, digest string, parentTs int64, stagesStorage storage.StagesStorage) (imagePkg.StageDescSet, error) {
	return m.lookup.GetStageDescSetByDigestFromStagesStorageCached(ctx, name, digest, parentTs, stagesStorage)
}

func (m *secondaryLookupStorageManager) GetStageDescSetByDigestFromStagesStorageWithCache(ctx context.Context, name, digest string, parentTs int64, stagesStorage storage.StagesStorage) (imagePkg.StageDescSet, error) {
	return m.lookup.GetStageDescSetByDigestFromStagesStorageWithCache(ctx, name, digest, parentTs, stagesStorage)
}

func (m *secondaryLookupStorageManager) CopySuitableStageDescByDigest(_ context.Context, desc *imagePkg.StageDesc, _, _ storage.StagesStorage, _ container_backend.ContainerBackend, _ string, _ imagePkg.LayerCompression) (*imagePkg.StageDesc, error) {
	copied := *desc
	info := *desc.Info
	info.Name = "repo:shared-digest-100"
	copied.Info = &info
	m.primary.desc = &copied
	m.primary.writes++
	return &copied, nil
}

type publicationContainerBackend struct {
	container_backend.ContainerBackend
}

var _ container_backend.ContainerBackend = (*publicationContainerBackend)(nil)

func (b *publicationContainerBackend) HasStapelBuildSupport() bool { return true }

var _ storage.PrimaryStagesStorage = (*primaryDescStagesStorage)(nil)

type primaryDescStagesStorage struct {
	storage.PrimaryStagesStorage
	desc *imagePkg.StageDesc
	err  error
}

func (s *primaryDescStagesStorage) Address() string {
	return "registry.example.com/project"
}

func (s *primaryDescStagesStorage) String() string {
	return s.Address()
}

func (s *primaryDescStagesStorage) GetStageDesc(_ context.Context, _ string, _ imagePkg.StageID) (*imagePkg.StageDesc, error) {
	return s.desc, s.err
}

func newDockerfileConsumer(targetPlatform, dependencyName string, importType config.DependencyImportType) *buildImage.Image {
	consumer, err := buildImage.NewImage(context.Background(), targetPlatform, "consumer", buildImage.NoBaseImage, buildImage.ImageOptions{})
	gomega.Expect(err).To(gomega.Succeed())
	consumer.IsDockerfileImage = true
	consumer.DockerfileImageConfig = &config.ImageFromDockerfile{Dependencies: []*config.Dependency{{
		From:    dependencyName,
		Imports: []*config.DependencyImport{{Type: importType, TargetBuildArg: "DEP"}},
	}}}
	return consumer
}
