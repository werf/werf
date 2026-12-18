package storage

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/werf/werf/v3/pkg/docker_registry"
	"github.com/werf/werf/v3/pkg/image"
)

// markerGuardedMethods write project metadata, so metaRepoMarkerStorage must
// override each one to plant the marker before delegating.
var markerGuardedMethods = []string{
	"AddManagedImage",
	"PostLastCleanupRecord",
	"PutImageMetadata",
	"RegisterStageCustomTag",
	"RmImageMetadata",
	"RmManagedImage",
	"UnregisterStageCustomTag",
}

// markerUnguardedMethods either read, or act on stages rather than on the
// project metadata routed through the meta-repo.
var markerUnguardedMethods = []string{
	"AddStageCustomTag",
	"Address",
	"CheckStageCustomTag",
	"ConstructStageImageName",
	"CopyFromStorage",
	"CreateRepo",
	"DeleteRejectedStageImage",
	"DeleteRejectedStageRecord",
	"DeleteRepo",
	"DeleteStage",
	"DeleteStageCustomTag",
	"ExportStage",
	"FetchImage",
	"FilterStageDescSetAndProcessRelatedData",
	"ForgetStage",
	"GetAllAndGroupImageMetadataByImageName",
	"GetClientIDRecords",
	"GetSyncServerRecords",
	"GetLastCleanupRecord",
	"GetManagedImages",
	"GetRejectedStageIDs",
	"GetStageCustomTagMetadata",
	"GetStageCustomTagMetadataIDs",
	"GetStageDesc",
	"GetStagesIDs",
	"GetStagesIDsByDigest",
	"IsImageMetadataExist",
	"IsManagedImageExist",
	"MutateAndPushImage",
	"PostClientIDRecord",
	"PostSyncServerRecord",
	"PostManifest",
	"PostMultiplatformImage",
	"RejectStage",
	"ShouldFetchImage",
	"StoreImage",
	"String",
}

type markerRegistry struct {
	docker_registry.Interface

	mu         sync.Mutex
	images     map[string]*image.Info
	pushCounts map[string]int
	copyErr    error
	copyNoop   bool
	deleteErr  error
}

func newMarkerRegistry() *markerRegistry {
	return &markerRegistry{
		images:     map[string]*image.Info{},
		pushCounts: map[string]int{},
	}
}

func refTag(reference string) string {
	i := strings.LastIndex(reference, ":")
	if i < 0 {
		return ""
	}
	return reference[i+1:]
}

func refRepo(reference string) string {
	i := strings.LastIndex(reference, ":")
	if i < 0 {
		return reference
	}
	return reference[:i]
}

func (r *markerRegistry) PushImage(_ context.Context, reference string, opts *docker_registry.PushImageOptions) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	labels := map[string]string{}
	if opts != nil {
		for k, v := range opts.Labels {
			labels[k] = v
		}
	}
	r.images[reference] = &image.Info{Name: reference, Tag: refTag(reference), Labels: labels}
	r.pushCounts[reference]++
	return nil
}

func (r *markerRegistry) TryGetRepoImage(_ context.Context, reference string) (*image.Info, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.images[reference], nil
}

func (r *markerRegistry) GetRepoImage(_ context.Context, reference string) (*image.Info, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.images[reference], nil
}

func (r *markerRegistry) IsTagExist(_ context.Context, reference string, _ ...docker_registry.Option) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.images[reference]
	return ok, nil
}

func (r *markerRegistry) DeleteRepoImage(_ context.Context, repoImage *image.Info) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.deleteErr != nil {
		return r.deleteErr
	}
	delete(r.images, repoImage.Name)
	return nil
}

func (r *markerRegistry) Tags(_ context.Context, reference string, _ ...docker_registry.Option) ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var res []string
	for name := range r.images {
		if refRepo(name) == reference {
			res = append(res, refTag(name))
		}
	}
	return res, nil
}

func (r *markerRegistry) CopyImage(_ context.Context, sourceReference, destinationReference string, _ docker_registry.CopyImageOptions) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.copyErr != nil {
		return r.copyErr
	}
	if r.copyNoop {
		return nil
	}
	src := r.images[sourceReference]
	if src == nil {
		return fmt.Errorf("source %q not found", sourceReference)
	}
	labels := map[string]string{}
	for k, v := range src.Labels {
		labels[k] = v
	}
	r.images[destinationReference] = &image.Info{Name: destinationReference, Tag: refTag(destinationReference), Labels: labels}
	return nil
}

func (r *markerRegistry) put(reference string, labels map[string]string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.images[reference] = &image.Info{Name: reference, Tag: refTag(reference), Labels: labels}
}

func (r *markerRegistry) putIndex(reference string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.images[reference] = &image.Info{Name: reference, Tag: refTag(reference), IsIndex: true}
}

func (r *markerRegistry) pushCount(reference string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pushCounts[reference]
}

func (r *markerRegistry) has(reference string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.images[reference]
	return ok
}

const (
	stagesRepo = "registry.example/stages"
	metaRepo   = "registry.example/meta"
	proj       = "myproject"
)

func newRepoStorage(reg docker_registry.Interface, address string) *RepoStagesStorage {
	return &RepoStagesStorage{RepoAddress: address, DockerRegistry: reg, skipMetaCheck: true}
}

var _ = Describe("meta-repo marker", func() {
	var reg *markerRegistry
	var stages *RepoStagesStorage

	BeforeEach(func() {
		reg = newMarkerRegistry()
		stages = newRepoStorage(reg, stagesRepo)
	})

	markerRef := func(project string) string {
		return fmt.Sprintf("%s:%s%s", stagesRepo, RepoMetaRepoMarker_ImageTagPrefix, getMetaRepoMarkerID(project))
	}

	Describe("CanonicalRepoAddress", func() {
		DescribeTable("resolves equivalent spellings to one address",
			func(address, expected string) {
				got, err := CanonicalRepoAddress(address)
				Expect(err).NotTo(HaveOccurred())
				Expect(got).To(Equal(expected))
			},
			Entry("drops the tag", "registry.example/meta:v1", "registry.example/meta"),
			Entry("keeps a tagless address", "registry.example/meta", "registry.example/meta"),
			Entry("expands a docker hub shorthand", "myproject", "index.docker.io/library/myproject"),
			Entry("normalizes the docker hub host", "docker.io/myuser/myproject", "index.docker.io/myuser/myproject"),
			Entry("keeps a port", "localhost:5000/meta:v1", "localhost:5000/meta"),
		)

		It("rejects an unparseable address", func() {
			_, err := CanonicalRepoAddress("registry.example/UPPERCASE")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("parse repo address"))
		})

		It("rejects an address that is not a container registry address", func() {
			_, err := CanonicalRepoAddress("archive:/tmp/repo.tar")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("is not a container registry address"))
		})
	})

	Describe("marker record", func() {
		It("round-trips address and found flag", func(ctx SpecContext) {
			addr, found, err := stages.GetMetaRepoMarker(ctx, proj)
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeFalse())
			Expect(addr).To(BeEmpty())

			Expect(stages.PutMetaRepoMarker(ctx, proj, "registry.example/meta")).To(Succeed())

			addr, found, err = stages.GetMetaRepoMarker(ctx, proj)
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())
			Expect(addr).To(Equal("registry.example/meta"))
			Expect(reg.has(markerRef(proj))).To(BeTrue())
		})

		It("reports a malformed marker as found with empty address", func(ctx SpecContext) {
			reg.put(markerRef(proj), map[string]string{image.WerfLabel: proj})
			addr, found, err := stages.GetMetaRepoMarker(ctx, proj)
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())
			Expect(addr).To(BeEmpty())
		})

		It("deletes idempotently", func(ctx SpecContext) {
			Expect(stages.RmMetaRepoMarker(ctx, proj)).To(Succeed())
			Expect(stages.PutMetaRepoMarker(ctx, proj, metaRepo)).To(Succeed())
			Expect(stages.RmMetaRepoMarker(ctx, proj)).To(Succeed())
			Expect(reg.has(markerRef(proj))).To(BeFalse())
		})

		It("refuses to delete a stage image occupying the marker tag", func(ctx SpecContext) {
			reg.putIndex(markerRef(proj))
			Expect(stages.RmMetaRepoMarker(ctx, proj)).NotTo(Succeed())
			Expect(reg.has(markerRef(proj))).To(BeTrue(), "a stage image at the marker tag must survive marker removal")
		})

		It("encodes the project with the managed-image slug (identity for tag-safe names)", func() {
			Expect(getMetaRepoMarkerID(proj)).To(Equal(proj))
		})
	})

	Describe("marker isolation from other namespaces", func() {
		It("is not classified as image-metadata by groupImageMetadataTagsByImageName", func(ctx SpecContext) {
			tags := []string{RepoMetaRepoMarker_ImageTagPrefix + getMetaRepoMarkerID(proj)}
			managed, notManaged, err := groupImageMetadataTagsByImageName(ctx, []string{"app"}, tags, RepoImageMetadataByCommitRecord_ImageTagPrefix)
			Expect(err).NotTo(HaveOccurred())
			Expect(managed).To(BeEmpty())
			Expect(notManaged).To(BeEmpty())
		})

		It("is not a metadata candidate tag", func() {
			Expect(isMetadataCandidateTag(RepoMetaRepoMarker_ImageTagPrefix + getMetaRepoMarkerID(proj))).To(BeFalse())
		})

		It("gates metadata detection to exact record formats", func() {
			Expect(isMetadataCandidateTag("cleanup")).To(BeTrue())
			Expect(isMetadataCandidateTag("cleanup-foo")).To(BeFalse())
			Expect(isMetadataCandidateTag("meta-abc_commit_stage")).To(BeTrue())
			Expect(isMetadataCandidateTag("meta-foo")).To(BeFalse())
		})

		It("with a -rejected-suffixed project name is not returned by GetRejectedStageIDs", func(ctx SpecContext) {
			rejectedProj := "myproj-rejected"
			Expect(stages.PutMetaRepoMarker(ctx, rejectedProj, metaRepo)).To(Succeed())
			ids, err := stages.GetRejectedStageIDs(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(ids).To(BeEmpty())
		})
	})

	Describe("collectMetadataRecords", func() {
		collectedTags := func(ctx context.Context) []string {
			sourceTags, err := stages.listMetaMigrationSourceTags(ctx)
			Expect(err).NotTo(HaveOccurred())
			records, err := stages.collectMetadataRecords(ctx, sourceTags, 1)
			Expect(err).NotTo(HaveOccurred())
			tags := make([]string, 0, len(records))
			for _, rec := range records {
				tags = append(tags, rec.tag)
			}
			return tags
		}

		It("collects each family and skips the rejected-stage and marker tags", func(ctx SpecContext) {
			reg.put(stagesRepo+":managed-image-app", map[string]string{image.WerfLabel: proj})
			reg.put(stagesRepo+":meta-abc_commit_stage", map[string]string{image.WerfLabel: proj})
			reg.put(stagesRepo+":custom-tag-meta-v1", map[string]string{image.WerfLabel: proj})
			reg.put(stagesRepo+":cleanup", map[string]string{image.WerfLabel: proj, RepoCleanUpRecord_LabelTimestamp: "123"})
			reg.put(stagesRepo+":abc-123-rejected", map[string]string{image.WerfLabel: proj})
			reg.put(markerRef(proj), map[string]string{image.WerfLabel: proj, RepoMetaRepoMarker_LabelMetaRepo: metaRepo})

			Expect(collectedTags(ctx)).To(ConsistOf("managed-image-app", "meta-abc_commit_stage", "custom-tag-meta-v1", "cleanup"))
		})

		It("ignores a cleanup record without the timestamp label", func(ctx SpecContext) {
			reg.put(stagesRepo+":cleanup", map[string]string{image.WerfLabel: proj})
			Expect(collectedTags(ctx)).To(BeEmpty())
		})

		DescribeTable("does not consult the werf label, since a repository holds one project",
			func(ctx SpecContext, tag string, labels map[string]string) {
				reg.put(stagesRepo+":"+tag, labels)
				Expect(collectedTags(ctx)).To(ConsistOf(tag))
			},
			Entry("unlabeled image-metadata", "meta-abc_commit_stage", map[string]string{}),
			Entry("unlabeled managed-image", "managed-image-app", map[string]string{}),
			Entry("empty werf label", "managed-image-app", map[string]string{image.WerfLabel: ""}),
			Entry("foreign werf label", "meta-abc_commit_stage", map[string]string{image.WerfLabel: "otherproject"}),
		)
	})

	Describe("decorator", func() {
		var meta *RepoStagesStorage

		newDecorator := func(cleanupDisabled bool) *metaRepoMarkerStorage {
			meta = newRepoStorage(reg, metaRepo)
			return &metaRepoMarkerStorage{
				PrimaryStagesStorage: meta,
				markerStore:          stages,
				projectName:          proj,
				metaRepoAddress:      metaRepo,
				cleanupDisabled:      cleanupDisabled,
			}
		}

		It("plants the marker on a managed-image write", func(ctx SpecContext) {
			d := newDecorator(false)
			Expect(d.AddManagedImage(ctx, proj, "app")).To(Succeed())
			Expect(reg.has(markerRef(proj))).To(BeTrue())
		})

		It("plants the marker on a deletion-only first use", func(ctx SpecContext) {
			d := newDecorator(false)
			Expect(d.RmManagedImage(ctx, proj, "app")).To(Succeed())
			Expect(reg.has(markerRef(proj))).To(BeTrue())
		})

		It("plants on an enabled cleanup-record-only write", func(ctx SpecContext) {
			d := newDecorator(false)
			Expect(d.PostLastCleanupRecord(ctx, proj)).To(Succeed())
			Expect(reg.has(markerRef(proj))).To(BeTrue())
		})

		It("does not plant when cleanup is disabled", func(ctx SpecContext) {
			d := newDecorator(true)
			Expect(d.PostLastCleanupRecord(ctx, proj)).To(Succeed())
			Expect(reg.has(markerRef(proj))).To(BeFalse())
		})

		It("writes neither record nor marker when cleanup is disabled", func(ctx SpecContext) {
			d := newDecorator(true)
			meta.cleanupDisabled = true
			Expect(d.PostLastCleanupRecord(ctx, proj)).To(Succeed())
			Expect(reg.has(fmt.Sprintf(RepoCleanUpRecord_ImageNameFormat, metaRepo))).To(BeFalse())
			Expect(reg.has(markerRef(proj))).To(BeFalse())
		})

		It("writes both record and marker when cleanup is enabled", func(ctx SpecContext) {
			d := newDecorator(false)
			Expect(d.PostLastCleanupRecord(ctx, proj)).To(Succeed())
			Expect(reg.has(fmt.Sprintf(RepoCleanUpRecord_ImageNameFormat, metaRepo))).To(BeTrue())
			Expect(reg.has(markerRef(proj))).To(BeTrue())
		})

		It("does not plant on read-only access", func(ctx SpecContext) {
			d := newDecorator(false)
			_, err := d.GetManagedImages(ctx, proj)
			Expect(err).NotTo(HaveOccurred())
			Expect(reg.has(markerRef(proj))).To(BeFalse())
		})

		It("fails when a conflicting marker already exists", func(ctx SpecContext) {
			Expect(stages.PutMetaRepoMarker(ctx, proj, "registry.example/other")).To(Succeed())
			d := newDecorator(false)
			err := d.AddManagedImage(ctx, proj, "app")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("must match"))
		})

		It("plants exactly once across repeated and concurrent writes", func(ctx SpecContext) {
			d := newDecorator(false)
			var wg sync.WaitGroup
			for i := 0; i < 10; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					defer GinkgoRecover()
					Expect(d.AddManagedImage(ctx, proj, "app")).To(Succeed())
				}()
			}
			wg.Wait()
			Expect(reg.pushCount(markerRef(proj))).To(Equal(1))
		})

		DescribeTable("plants the marker on every metadata write",
			func(ctx SpecContext, write func(ctx context.Context, d *metaRepoMarkerStorage) error) {
				d := newDecorator(false)
				Expect(write(ctx, d)).To(Succeed())
				Expect(reg.has(markerRef(proj))).To(BeTrue())
			},
			Entry("AddManagedImage", func(ctx context.Context, d *metaRepoMarkerStorage) error {
				return d.AddManagedImage(ctx, proj, "app")
			}),
			Entry("RmManagedImage", func(ctx context.Context, d *metaRepoMarkerStorage) error {
				return d.RmManagedImage(ctx, proj, "app")
			}),
			Entry("PutImageMetadata", func(ctx context.Context, d *metaRepoMarkerStorage) error {
				return d.PutImageMetadata(ctx, proj, "app", "commit", "stage")
			}),
			Entry("RmImageMetadata", func(ctx context.Context, d *metaRepoMarkerStorage) error {
				return d.RmImageMetadata(ctx, proj, "app", "commit", "stage")
			}),
			Entry("RegisterStageCustomTag", func(ctx context.Context, d *metaRepoMarkerStorage) error {
				stageDesc := &image.StageDesc{StageID: image.NewStageID("digest", 1)}
				return d.RegisterStageCustomTag(ctx, proj, stageDesc, "release")
			}),
			Entry("UnregisterStageCustomTag", func(ctx context.Context, d *metaRepoMarkerStorage) error {
				reg.put(makeRepoCustomTagMetadataRecord(metaRepo, "release"), nil)
				return d.UnregisterStageCustomTag(ctx, "release")
			}),
			Entry("PostLastCleanupRecord", func(ctx context.Context, d *metaRepoMarkerStorage) error {
				return d.PostLastCleanupRecord(ctx, proj)
			}),
		)

		// metaRepoMarkerStorage embeds the PrimaryStagesStorage interface, so a
		// method it does not override is forwarded to the meta storage unwrapped
		// and writes metadata without planting the marker — and the compile-time
		// interface check still passes. Pin the method set so growing the
		// interface forces a decision about the new method.
		It("classifies every PrimaryStagesStorage method", func() {
			iface := reflect.TypeOf((*PrimaryStagesStorage)(nil)).Elem()

			methods := make([]string, 0, iface.NumMethod())
			for i := 0; i < iface.NumMethod(); i++ {
				methods = append(methods, iface.Method(i).Name)
			}

			Expect(methods).To(ConsistOf(append(markerGuardedMethods, markerUnguardedMethods...)),
				"PrimaryStagesStorage changed: a method that writes project metadata must be overridden in metaRepoMarkerStorage, covered by the table above and listed in markerGuardedMethods; anything else goes into markerUnguardedMethods")
		})
	})

	Describe("SetupMetaRepoSafeguard", func() {
		var meta *RepoStagesStorage
		BeforeEach(func() { meta = newRepoStorage(reg, metaRepo) })

		It("skips non-registry stages storage", func(ctx SpecContext) {
			local := NewLocalStagesStorage(nil)
			got, err := SetupMetaRepoSafeguard(ctx, proj, local, meta, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(got).To(BeIdenticalTo(meta))
		})

		It("legacy: no flag, no marker → passthrough", func(ctx SpecContext) {
			got, err := SetupMetaRepoSafeguard(ctx, proj, stages, stages, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(got).To(BeIdenticalTo(stages))
		})

		It("no flag but marker present → hard error", func(ctx SpecContext) {
			Expect(stages.PutMetaRepoMarker(ctx, proj, metaRepo)).To(Succeed())
			_, err := SetupMetaRepoSafeguard(ctx, proj, stages, stages, false)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("pass --meta-repo"))
		})

		It("rejects a malformed marker (present, no address)", func(ctx SpecContext) {
			reg.put(markerRef(proj), map[string]string{image.WerfLabel: proj})
			_, err := SetupMetaRepoSafeguard(ctx, proj, stages, meta, false)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("malformed"))
		})

		It("configured + matching marker → decorated", func(ctx SpecContext) {
			Expect(stages.PutMetaRepoMarker(ctx, proj, metaRepo)).To(Succeed())
			got, err := SetupMetaRepoSafeguard(ctx, proj, stages, meta, false)
			Expect(err).NotTo(HaveOccurred())
			_, ok := got.(*metaRepoMarkerStorage)
			Expect(ok).To(BeTrue())
		})

		It("configured + mismatching marker → hard error", func(ctx SpecContext) {
			Expect(stages.PutMetaRepoMarker(ctx, proj, "registry.example/other")).To(Succeed())
			_, err := SetupMetaRepoSafeguard(ctx, proj, stages, meta, false)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("they must match"))
		})

		It("configured + no marker + metadata already in --repo → decorated", func(ctx SpecContext) {
			reg.put(stagesRepo+":managed-image-app", map[string]string{image.WerfLabel: proj})
			got, err := SetupMetaRepoSafeguard(ctx, proj, stages, meta, false)
			Expect(err).NotTo(HaveOccurred())
			_, ok := got.(*metaRepoMarkerStorage)
			Expect(ok).To(BeTrue())
		})

		It("configured + no marker + clean repo → decorated", func(ctx SpecContext) {
			got, err := SetupMetaRepoSafeguard(ctx, proj, stages, meta, false)
			Expect(err).NotTo(HaveOccurred())
			_, ok := got.(*metaRepoMarkerStorage)
			Expect(ok).To(BeTrue())
		})

		It("meta-repo equal to repo + marker to a distinct repo → hard error", func(ctx SpecContext) {
			Expect(stages.PutMetaRepoMarker(ctx, proj, metaRepo)).To(Succeed())
			sameMeta := newRepoStorage(reg, stagesRepo)
			_, err := SetupMetaRepoSafeguard(ctx, proj, stages, sameMeta, false)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("resolves to the same repository as --repo"))
			Expect(err.Error()).To(ContainSubstring(metaRepo))
			Expect(err.Error()).To(ContainSubstring("werf meta-repo detach"))
		})

		It("refuses when the marker tag is occupied by a multi-platform stage image", func(ctx SpecContext) {
			reg.putIndex(markerRef(proj))
			_, err := SetupMetaRepoSafeguard(ctx, proj, stages, meta, false)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("reserves that tag for the meta-repo safeguard"))
			Expect(err.Error()).NotTo(ContainSubstring("malformed"))
		})

		It("refuses when the marker tag is occupied by a stage image", func(ctx SpecContext) {
			reg.put(markerRef(proj), map[string]string{
				image.WerfLabel:                   proj,
				image.WerfStageContentDigestLabel: "deadbeef",
			})
			_, err := SetupMetaRepoSafeguard(ctx, proj, stages, meta, false)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("reserves that tag for the meta-repo safeguard"))
		})

		It("meta-repo equal to repo + no marker → passthrough", func(ctx SpecContext) {
			sameMeta := newRepoStorage(reg, stagesRepo)
			got, err := SetupMetaRepoSafeguard(ctx, proj, stages, sameMeta, false)
			Expect(err).NotTo(HaveOccurred())
			_, ok := got.(*metaRepoMarkerStorage)
			Expect(ok).To(BeFalse())
		})
	})

	Describe("MigrateMetaRepo", func() {
		var meta *RepoStagesStorage
		BeforeEach(func() {
			meta = newRepoStorage(reg, metaRepo)
			reg.put(stagesRepo+":managed-image-app", map[string]string{image.WerfLabel: proj})
			reg.put(stagesRepo+":meta-abc_commit_stage", map[string]string{image.WerfLabel: proj})
			reg.put(stagesRepo+":abc-123-rejected", map[string]string{image.WerfLabel: proj})
		})

		It("copies the metadata records, plants the marker, keeps the source", func(ctx SpecContext) {
			Expect(MigrateMetaRepo(ctx, proj, stages, meta, MigrateMetaRepoOptions{})).To(Succeed())
			Expect(reg.has(metaRepo + ":managed-image-app")).To(BeTrue())
			Expect(reg.has(metaRepo + ":meta-abc_commit_stage")).To(BeTrue())
			Expect(reg.has(metaRepo + ":abc-123-rejected")).To(BeFalse())
			Expect(reg.has(stagesRepo + ":managed-image-app")).To(BeTrue())
			addr, found, _ := stages.GetMetaRepoMarker(ctx, proj)
			Expect(found).To(BeTrue())
			Expect(addr).To(Equal(metaRepo))
		})

		It("succeeds and plants the marker for a project with no metadata", func(ctx SpecContext) {
			emptyReg := newMarkerRegistry()
			src := newRepoStorage(emptyReg, stagesRepo)
			dst := newRepoStorage(emptyReg, metaRepo)
			Expect(MigrateMetaRepo(ctx, proj, src, dst, MigrateMetaRepoOptions{})).To(Succeed())
			addr, found, _ := src.GetMetaRepoMarker(ctx, proj)
			Expect(found).To(BeTrue())
			Expect(addr).To(Equal(metaRepo))
		})

		It("takes a source holding only synchronization records for a stages repo without metadata", func(ctx SpecContext) {
			emptyReg := newMarkerRegistry()
			emptyReg.put(stagesRepo+":client-id-abc-123", map[string]string{image.WerfLabel: proj})
			emptyReg.put(stagesRepo+":sync-server", map[string]string{image.WerfLabel: proj})
			src := newRepoStorage(emptyReg, stagesRepo)
			dst := newRepoStorage(emptyReg, metaRepo)
			Expect(MigrateMetaRepo(ctx, proj, src, dst, MigrateMetaRepoOptions{})).To(Succeed())
			addr, found, _ := src.GetMetaRepoMarker(ctx, proj)
			Expect(found).To(BeTrue())
			Expect(addr).To(Equal(metaRepo))
		})

		It("asks for the stages repo on a re-run over a source that holds nothing but the marker", func(ctx SpecContext) {
			emptyReg := newMarkerRegistry()
			src := newRepoStorage(emptyReg, stagesRepo)
			dst := newRepoStorage(emptyReg, metaRepo)
			Expect(MigrateMetaRepo(ctx, proj, src, dst, MigrateMetaRepoOptions{})).To(Succeed())

			err := MigrateMetaRepo(ctx, proj, src, dst, MigrateMetaRepoOptions{})
			Expect(err).To(MatchError(ContainSubstring("pass the project's stages repo as --repo")))

			Expect(MigrateMetaRepo(ctx, proj, src, dst, MigrateMetaRepoOptions{StagesRepo: src})).To(Succeed())
		})

		It("migrates a source with stages that is also named as the stages repo", func(ctx SpecContext) {
			Expect(MigrateMetaRepo(ctx, proj, stages, meta, MigrateMetaRepoOptions{StagesRepo: newRepoStorage(reg, stagesRepo+":latest")})).To(Succeed())

			Expect(reg.has(metaRepo + ":managed-image-app")).To(BeTrue())
			addr, found, err := stages.GetMetaRepoMarker(ctx, proj)
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())
			Expect(addr).To(Equal(metaRepo))
		})

		It("is idempotent and skips already-present destination records", func(ctx SpecContext) {
			reg.put(metaRepo+":managed-image-app", map[string]string{image.WerfLabel: proj})
			Expect(MigrateMetaRepo(ctx, proj, stages, meta, MigrateMetaRepoOptions{})).To(Succeed())
			Expect(reg.has(metaRepo + ":meta-abc_commit_stage")).To(BeTrue())
		})

		It("rejects a source marker pointing at a different meta-repo", func(ctx SpecContext) {
			Expect(stages.PutMetaRepoMarker(ctx, proj, "registry.example/other")).To(Succeed())
			err := MigrateMetaRepo(ctx, proj, stages, meta, MigrateMetaRepoOptions{})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("refusing to migrate"))
		})

		It("refuses when --meta-repo resolves to the same repo as --repo and deletes nothing", func(ctx SpecContext) {
			sameMeta := newRepoStorage(reg, stagesRepo)
			err := MigrateMetaRepo(ctx, proj, stages, sameMeta, MigrateMetaRepoOptions{RemoveSource: true})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("same repository"))
			Expect(reg.has(stagesRepo + ":managed-image-app")).To(BeTrue())
			Expect(reg.has(stagesRepo + ":meta-abc_commit_stage")).To(BeTrue())
		})

		It("refuses when a destination record is a stage image rather than metadata", func(ctx SpecContext) {
			reg.putIndex(metaRepo + ":managed-image-app")
			err := MigrateMetaRepo(ctx, proj, stages, meta, MigrateMetaRepoOptions{})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("not a valid metadata record"))
		})

		It("refuses to delete source when the destination cleanup record lacks the timestamp", func(ctx SpecContext) {
			reg.put(stagesRepo+":cleanup", map[string]string{image.WerfLabel: proj, RepoCleanUpRecord_LabelTimestamp: "123"})
			reg.put(metaRepo+":cleanup", map[string]string{image.WerfLabel: proj})
			err := MigrateMetaRepo(ctx, proj, stages, meta, MigrateMetaRepoOptions{RemoveSource: true})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("not a valid metadata record"))
			Expect(reg.has(stagesRepo + ":cleanup")).To(BeTrue())
		})

		It("keeps the destination cleanup record over the source one", func(ctx SpecContext) {
			reg.put(stagesRepo+":cleanup", map[string]string{image.WerfLabel: proj, RepoCleanUpRecord_LabelTimestamp: "999"})
			reg.put(metaRepo+":cleanup", map[string]string{image.WerfLabel: proj, RepoCleanUpRecord_LabelTimestamp: "111"})
			Expect(MigrateMetaRepo(ctx, proj, stages, meta, MigrateMetaRepoOptions{RemoveSource: true})).To(Succeed())
			img, err := reg.TryGetRepoImage(ctx, metaRepo+":cleanup")
			Expect(err).NotTo(HaveOccurred())
			Expect(img).NotTo(BeNil())
			Expect(img.Labels[RepoCleanUpRecord_LabelTimestamp]).To(Equal("111"))
			Expect(reg.has(stagesRepo + ":cleanup")).To(BeFalse())
		})

		It("keeps the retargeted destination custom-tag metadata over the source one", func(ctx SpecContext) {
			reg.put(stagesRepo+":custom-tag-meta-tag1", map[string]string{
				image.WerfLabel:                         proj,
				image.WerfCustomTagMetadataStageIDLabel: "stage-b",
				image.WerfCustomTagMetadataTag:          "tag1",
			})
			reg.put(metaRepo+":custom-tag-meta-tag1", map[string]string{
				image.WerfLabel:                         proj,
				image.WerfCustomTagMetadataStageIDLabel: "stage-a",
				image.WerfCustomTagMetadataTag:          "tag1",
			})
			Expect(MigrateMetaRepo(ctx, proj, stages, meta, MigrateMetaRepoOptions{})).To(Succeed())
			img, err := reg.TryGetRepoImage(ctx, metaRepo+":custom-tag-meta-tag1")
			Expect(err).NotTo(HaveOccurred())
			Expect(img).NotTo(BeNil())
			Expect(img.Labels[image.WerfCustomTagMetadataStageIDLabel]).To(Equal("stage-a"))
		})

		It("never migrates or deletes a multi-platform custom tag alias that collides with a metadata tag", func(ctx SpecContext) {
			reg.putIndex(stagesRepo + ":managed-image-release")
			reg.putIndex(stagesRepo + ":custom-tag-meta-release")
			reg.putIndex(stagesRepo + ":meta-a_b_c")

			Expect(MigrateMetaRepo(ctx, proj, stages, meta, MigrateMetaRepoOptions{RemoveSource: true})).To(Succeed())

			Expect(reg.has(stagesRepo+":managed-image-release")).To(BeTrue(), "an index reached through a colliding alias carries no labels and must never be deleted")
			Expect(reg.has(stagesRepo + ":custom-tag-meta-release")).To(BeTrue())
			Expect(reg.has(stagesRepo + ":meta-a_b_c")).To(BeTrue())
			Expect(reg.has(metaRepo + ":managed-image-release")).To(BeFalse())
		})

		It("never migrates or deletes a custom tag alias that collides with a metadata tag", func(ctx SpecContext) {
			stageLabels := map[string]string{
				image.WerfLabel:                   proj,
				image.WerfStageContentDigestLabel: "deadbeef",
			}
			reg.put(stagesRepo+":managed-image-release", stageLabels)
			reg.put(stagesRepo+":custom-tag-meta-release", stageLabels)
			reg.put(stagesRepo+":meta-a_b_c", stageLabels)

			Expect(MigrateMetaRepo(ctx, proj, stages, meta, MigrateMetaRepoOptions{RemoveSource: true})).To(Succeed())

			Expect(reg.has(stagesRepo+":managed-image-release")).To(BeTrue(), "a stage manifest reached through a colliding alias must never be deleted")
			Expect(reg.has(stagesRepo + ":custom-tag-meta-release")).To(BeTrue())
			Expect(reg.has(stagesRepo + ":meta-a_b_c")).To(BeTrue())
			Expect(reg.has(metaRepo+":managed-image-release")).To(BeFalse(), "and must not be copied into the meta-repo")
			Expect(reg.has(metaRepo + ":custom-tag-meta-release")).To(BeFalse())
			Expect(reg.has(metaRepo + ":meta-a_b_c")).To(BeFalse())
		})

		It("leaves source intact when a copy fails", func(ctx SpecContext) {
			reg.copyErr = fmt.Errorf("boom")
			err := MigrateMetaRepo(ctx, proj, stages, meta, MigrateMetaRepoOptions{RemoveSource: true})
			Expect(err).To(HaveOccurred())
			Expect(reg.has(stagesRepo + ":managed-image-app")).To(BeTrue())
			_, found, err := stages.GetMetaRepoMarker(ctx, proj)
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeFalse(), "the marker must not point at a meta-repo that lacks the metadata")
		})

		It("removes source after a verified copy", func(ctx SpecContext) {
			Expect(MigrateMetaRepo(ctx, proj, stages, meta, MigrateMetaRepoOptions{RemoveSource: true})).To(Succeed())
			Expect(reg.has(stagesRepo + ":managed-image-app")).To(BeFalse())
			Expect(reg.has(stagesRepo + ":meta-abc_commit_stage")).To(BeFalse())
			Expect(reg.has(metaRepo + ":managed-image-app")).To(BeTrue())
		})

		It("keeps the source when the destination is absent despite a reported copy", func(ctx SpecContext) {
			reg.copyNoop = true
			err := MigrateMetaRepo(ctx, proj, stages, meta, MigrateMetaRepoOptions{RemoveSource: true})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("not deleting source"))
			Expect(reg.has(stagesRepo + ":managed-image-app")).To(BeTrue())
			Expect(reg.has(stagesRepo + ":meta-abc_commit_stage")).To(BeTrue())
		})

		It("moves an unlabeled legacy record like any other", func(ctx SpecContext) {
			reg.put(stagesRepo+":managed-image-legacy", map[string]string{})
			Expect(MigrateMetaRepo(ctx, proj, stages, meta, MigrateMetaRepoOptions{RemoveSource: true})).To(Succeed())
			Expect(reg.has(metaRepo + ":managed-image-legacy")).To(BeTrue())
			Expect(reg.has(stagesRepo + ":managed-image-legacy")).To(BeFalse())
		})

		It("copies an unlabeled legacy record without --remove-source", func(ctx SpecContext) {
			reg.put(stagesRepo+":managed-image-legacy", map[string]string{})
			Expect(MigrateMetaRepo(ctx, proj, stages, meta, MigrateMetaRepoOptions{})).To(Succeed())
			Expect(reg.has(metaRepo + ":managed-image-legacy")).To(BeTrue())
			Expect(reg.has(stagesRepo + ":managed-image-legacy")).To(BeTrue())
		})
	})

	Describe("MigrateMetaRepo between meta-repos", func() {
		const newMetaRepo = "registry.example/new-meta"

		var oldMeta, newMeta *RepoStagesStorage

		oldMetaMarkerRef := fmt.Sprintf("%s:%s%s", metaRepo, RepoMetaRepoMarker_ImageTagPrefix, getMetaRepoMarkerID(proj))

		BeforeEach(func() {
			oldMeta = newRepoStorage(reg, metaRepo)
			newMeta = newRepoStorage(reg, newMetaRepo)
			reg.put(stagesRepo+":stage-1", map[string]string{image.WerfLabel: proj, image.WerfStageContentDigestLabel: "deadbeef"})
			reg.put(metaRepo+":managed-image-app", map[string]string{image.WerfLabel: proj})
			reg.put(metaRepo+":meta-abc_commit_stage", map[string]string{image.WerfLabel: proj})
		})

		DescribeTable("moves the metadata and points the stages repo safeguard at the new meta-repo",
			func(ctx SpecContext, initialMarker string) {
				if initialMarker != "" {
					Expect(stages.PutMetaRepoMarker(ctx, proj, initialMarker)).To(Succeed())
				}

				Expect(MigrateMetaRepo(ctx, proj, oldMeta, newMeta, MigrateMetaRepoOptions{StagesRepo: stages, RemoveSource: true})).To(Succeed())

				Expect(reg.has(newMetaRepo + ":managed-image-app")).To(BeTrue())
				Expect(reg.has(newMetaRepo + ":meta-abc_commit_stage")).To(BeTrue())
				Expect(reg.has(metaRepo + ":managed-image-app")).To(BeFalse())
				Expect(reg.has(metaRepo + ":meta-abc_commit_stage")).To(BeFalse())

				addr, found, err := stages.GetMetaRepoMarker(ctx, proj)
				Expect(err).NotTo(HaveOccurred())
				Expect(found).To(BeTrue())
				Expect(addr).To(Equal(newMetaRepo))
				Expect(reg.has(oldMetaMarkerRef)).To(BeFalse(), "nothing reads a marker stored in a meta-repo")

				_, err = SetupMetaRepoSafeguard(ctx, proj, stages, newMeta, false)
				Expect(err).NotTo(HaveOccurred())
				_, err = SetupMetaRepoSafeguard(ctx, proj, stages, oldMeta, false)
				Expect(err).To(MatchError(ContainSubstring("they must match")))
			},
			Entry("when the safeguard points at the old meta-repo", metaRepo),
			Entry("when the stages repo has no safeguard yet", ""),
			Entry("when an interrupted run already switched the safeguard", newMetaRepo),
		)

		It("refuses when the stages repo safeguard points at an unrelated meta-repo", func(ctx SpecContext) {
			Expect(stages.PutMetaRepoMarker(ctx, proj, "registry.example/other")).To(Succeed())

			err := MigrateMetaRepo(ctx, proj, oldMeta, newMeta, MigrateMetaRepoOptions{StagesRepo: stages, RemoveSource: true})
			Expect(err).To(MatchError(ContainSubstring("refusing to migrate")))

			Expect(reg.has(newMetaRepo + ":managed-image-app")).To(BeFalse())
			Expect(reg.has(metaRepo + ":managed-image-app")).To(BeTrue())
			addr, _, err := stages.GetMetaRepoMarker(ctx, proj)
			Expect(err).NotTo(HaveOccurred())
			Expect(addr).To(Equal("registry.example/other"))
		})

		It("refuses to move the metadata into the stages repo itself", func(ctx SpecContext) {
			Expect(stages.PutMetaRepoMarker(ctx, proj, metaRepo)).To(Succeed())

			err := MigrateMetaRepo(ctx, proj, oldMeta, newRepoStorage(reg, stagesRepo+":latest"), MigrateMetaRepoOptions{StagesRepo: stages, RemoveSource: true})
			Expect(err).To(MatchError(ContainSubstring("same repository as --repo")))

			Expect(reg.has(stagesRepo + ":managed-image-app")).To(BeFalse())
			Expect(reg.has(metaRepo + ":managed-image-app")).To(BeTrue())
			addr, _, err := stages.GetMetaRepoMarker(ctx, proj)
			Expect(err).NotTo(HaveOccurred())
			Expect(addr).To(Equal(metaRepo))
		})

		It("leaves the stages repo safeguard on the old meta-repo when a copy fails", func(ctx SpecContext) {
			Expect(stages.PutMetaRepoMarker(ctx, proj, metaRepo)).To(Succeed())
			reg.copyErr = fmt.Errorf("boom")

			err := MigrateMetaRepo(ctx, proj, oldMeta, newMeta, MigrateMetaRepoOptions{StagesRepo: stages, RemoveSource: true})
			Expect(err).To(MatchError(ContainSubstring("boom")))

			Expect(reg.has(metaRepo + ":managed-image-app")).To(BeTrue())
			addr, _, err := stages.GetMetaRepoMarker(ctx, proj)
			Expect(err).NotTo(HaveOccurred())
			Expect(addr).To(Equal(metaRepo))
		})

		It("switches the stages repo safeguard before removing the source records", func(ctx SpecContext) {
			Expect(stages.PutMetaRepoMarker(ctx, proj, metaRepo)).To(Succeed())
			reg.deleteErr = fmt.Errorf("boom")

			err := MigrateMetaRepo(ctx, proj, oldMeta, newMeta, MigrateMetaRepoOptions{StagesRepo: stages, RemoveSource: true})
			Expect(err).To(MatchError(ContainSubstring("boom")))

			Expect(reg.has(newMetaRepo + ":managed-image-app")).To(BeTrue())
			addr, _, err := stages.GetMetaRepoMarker(ctx, proj)
			Expect(err).NotTo(HaveOccurred())
			Expect(addr).To(Equal(newMetaRepo))
		})

		It("moves a metadata record whose tag ends like a rejected-stage record", func(ctx SpecContext) {
			Expect(stages.PutMetaRepoMarker(ctx, proj, metaRepo)).To(Succeed())
			reg.put(metaRepo+":managed-image-app-rejected", map[string]string{image.WerfLabel: proj})

			Expect(MigrateMetaRepo(ctx, proj, oldMeta, newMeta, MigrateMetaRepoOptions{StagesRepo: stages, RemoveSource: true})).To(Succeed())

			Expect(reg.has(newMetaRepo + ":managed-image-app-rejected")).To(BeTrue())
			Expect(reg.has(metaRepo + ":managed-image-app-rejected")).To(BeFalse())
		})

		It("refuses a source that holds stages when another repo is named as the stages repo", func(ctx SpecContext) {
			const otherStagesRepo = "registry.example/other-stages"
			reg.put(stagesRepo+":managed-image-app", map[string]string{image.WerfLabel: proj})
			otherStages := newRepoStorage(reg, otherStagesRepo)

			err := MigrateMetaRepo(ctx, proj, stages, newMeta, MigrateMetaRepoOptions{StagesRepo: otherStages, RemoveSource: true})
			Expect(err).To(MatchError(ContainSubstring("is not a meta-repo")))

			Expect(reg.has(newMetaRepo + ":managed-image-app")).To(BeFalse())
			Expect(reg.has(stagesRepo + ":managed-image-app")).To(BeTrue())
			_, found, err := otherStages.GetMetaRepoMarker(ctx, proj)
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeFalse())
		})

		It("refuses a source that holds metadata but no stages unless the stages repo is given", func(ctx SpecContext) {
			Expect(stages.PutMetaRepoMarker(ctx, proj, metaRepo)).To(Succeed())
			reg.put(metaRepo+":client-id-abc-123", map[string]string{image.WerfLabel: proj})
			reg.put(metaRepo+":sync-server", map[string]string{image.WerfLabel: proj})

			err := MigrateMetaRepo(ctx, proj, oldMeta, newMeta, MigrateMetaRepoOptions{RemoveSource: true})
			Expect(err).To(MatchError(ContainSubstring("pass the project's stages repo as --repo")))

			Expect(reg.has(newMetaRepo + ":managed-image-app")).To(BeFalse())
			Expect(reg.has(metaRepo + ":managed-image-app")).To(BeTrue())
			addr, _, err := stages.GetMetaRepoMarker(ctx, proj)
			Expect(err).NotTo(HaveOccurred())
			Expect(addr).To(Equal(metaRepo))
		})

		It("refuses a meta-repo that an earlier run emptied and left with nothing but a marker", func(ctx SpecContext) {
			Expect(stages.PutMetaRepoMarker(ctx, proj, metaRepo)).To(Succeed())
			Expect(reg.DeleteRepoImage(ctx, &image.Info{Name: metaRepo + ":managed-image-app"})).To(Succeed())
			Expect(reg.DeleteRepoImage(ctx, &image.Info{Name: metaRepo + ":meta-abc_commit_stage"})).To(Succeed())
			reg.put(metaRepo+":client-id-abc-123", map[string]string{image.WerfLabel: proj})
			reg.put(oldMetaMarkerRef, map[string]string{image.WerfLabel: proj, RepoMetaRepoMarker_LabelMetaRepo: newMetaRepo})

			err := MigrateMetaRepo(ctx, proj, oldMeta, newMeta, MigrateMetaRepoOptions{RemoveSource: true})
			Expect(err).To(MatchError(ContainSubstring("pass the project's stages repo as --repo")))

			Expect(reg.pushCount(oldMetaMarkerRef)).To(BeZero())
			addr, _, err := stages.GetMetaRepoMarker(ctx, proj)
			Expect(err).NotTo(HaveOccurred())
			Expect(addr).To(Equal(metaRepo))
		})

		It("migrates a stage-less source that is explicitly named as the stages repo", func(ctx SpecContext) {
			Expect(MigrateMetaRepo(ctx, proj, oldMeta, newMeta, MigrateMetaRepoOptions{StagesRepo: newRepoStorage(reg, metaRepo+":latest")})).To(Succeed())

			Expect(reg.has(newMetaRepo + ":managed-image-app")).To(BeTrue())
			addr, found, err := oldMeta.GetMetaRepoMarker(ctx, proj)
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())
			Expect(addr).To(Equal(newMetaRepo))
		})
	})
})
