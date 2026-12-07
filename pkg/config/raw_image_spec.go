package config

import (
	"context"
	"fmt"

	"github.com/werf/werf/v3/pkg/werf/global_warnings"
)

type rawImageSpec struct {
	Author       string                `yaml:"author,omitempty"`
	ClearHistory bool                  `yaml:"clearHistory,omitempty"`
	Config       *rawImageSpecConfig   `yaml:"config,omitempty"`
	Manifest     *rawImageSpecManifest `yaml:"manifest,omitempty"`

	rawStapelImage         *rawStapelImage         `yaml:"-"` // possible parent
	rawImageFromDockerfile *rawImageFromDockerfile `yaml:"-"` // possible parent

	UnsupportedAttributes map[string]interface{} `yaml:",inline"`
}

type rawImageSpecManifest struct {
	Annotations map[string]interface{} `yaml:"annotations,omitempty"`

	rawImageSpec *rawImageSpec `yaml:"-"` // parent

	UnsupportedAttributes map[string]interface{} `yaml:",inline"`
}

type rawImageSpecConfig struct {
	KeepEssentialWerfLabels bool `yaml:"keepEssentialWerfLabels,omitempty"`

	ClearWerfLabels bool `yaml:"clearWerfLabels,omitempty"` // Deprecated: no longer has any effect.
	ClearCmd        bool `yaml:"clearCmd,omitempty"`
	ClearEntrypoint bool `yaml:"clearEntrypoint,omitempty"`
	ClearUser       bool `yaml:"clearUser,omitempty"`
	ClearWorkingDir bool `yaml:"clearWorkingDir,omitempty"`

	RemoveLabels  []string `yaml:"removeLabels,omitempty"`
	RemoveVolumes []string `yaml:"removeVolumes,omitempty"`
	RemoveEnv     []string `yaml:"removeEnv,omitempty"`

	Volumes     []string          `yaml:"volumes,omitempty"`
	Labels      map[string]string `yaml:"labels,omitempty"`
	Env         map[string]string `yaml:"env,omitempty"`
	Expose      []string          `yaml:"expose,omitempty"`
	User        string            `yaml:"user,omitempty"`
	Cmd         []string          `yaml:"cmd,omitempty"`
	Entrypoint  []string          `yaml:"entrypoint,omitempty"`
	WorkingDir  string            `yaml:"workingDir,omitempty"`
	StopSignal  string            `yaml:"stopSignal,omitempty"`
	Healthcheck *healthConfig     `yaml:"healthcheck,omitempty"`

	rawImageSpec *rawImageSpec `yaml:"-"` // parent

	UnsupportedAttributes map[string]interface{} `yaml:",inline"`
}

type healthConfig struct {
	Test        []string `json:"test,omitempty"`
	Interval    int      `json:"interval,omitempty"`
	Timeout     int      `json:"timeout,omitempty"`
	StartPeriod int      `json:"startPeriod,omitempty"`
	Retries     int      `json:"retries,omitempty"`
}

func (s *rawImageSpec) doc() *doc {
	if s.rawStapelImage != nil {
		return s.rawStapelImage.doc
	} else if s.rawImageFromDockerfile != nil {
		return s.rawImageFromDockerfile.doc
	} else {
		panic("runtime error")
	}
}

func (s *rawImageSpec) UnmarshalYAML(unmarshal func(interface{}) error) error {
	switch parent := parentStack.Peek().(type) {
	case *rawStapelImage:
		s.rawStapelImage = parent
	case *rawImageFromDockerfile:
		s.rawImageFromDockerfile = parent
	}

	parentStack.Push(s)
	type plain rawImageSpec
	err := unmarshal((*plain)(s))
	parentStack.Pop()
	if err != nil {
		return err
	}

	if err := checkOverflow(s.UnsupportedAttributes, s, s.doc()); err != nil {
		return err
	}

	return nil
}

func (s *rawImageSpecManifest) UnmarshalYAML(unmarshal func(interface{}) error) error {
	if parent, ok := parentStack.Peek().(*rawImageSpec); ok {
		s.rawImageSpec = parent
	}

	parentStack.Push(s)
	type plain rawImageSpecManifest
	err := unmarshal((*plain)(s))
	parentStack.Pop()
	if err != nil {
		return err
	}

	if err := checkOverflow(s.UnsupportedAttributes, nil, s.rawImageSpec.doc()); err != nil {
		return err
	}

	for key, value := range s.Annotations {
		if _, ok := value.(string); !ok {
			return newDetailedConfigError(fmt.Sprintf("imageSpec.manifest.annotations value of %q must be a quoted string", key), nil, s.rawImageSpec.doc())
		}
	}

	return nil
}

func (s *rawImageSpecManifest) stringAnnotations() map[string]string {
	if s.Annotations == nil {
		return nil
	}

	annotations := make(map[string]string, len(s.Annotations))
	for key, value := range s.Annotations {
		annotations[key] = value.(string)
	}

	return annotations
}

func (s *rawImageSpecConfig) UnmarshalYAML(unmarshal func(interface{}) error) error {
	if parent, ok := parentStack.Peek().(*rawImageSpec); ok {
		s.rawImageSpec = parent
	}

	parentStack.Push(s)
	type plain rawImageSpecConfig
	err := unmarshal((*plain)(s))
	parentStack.Pop()
	if err != nil {
		return err
	}

	if err := checkOverflow(s.UnsupportedAttributes, nil, s.rawImageSpec.doc()); err != nil {
		return err
	}

	return nil
}

func (s *rawImageSpec) toDirective() *ImageSpec {
	imageSpec := &ImageSpec{raw: s}

	imageSpec.Author = s.Author
	imageSpec.ClearHistory = s.ClearHistory

	if s.Config != nil {
		imageSpec.KeepEssentialWerfLabels = s.Config.KeepEssentialWerfLabels

		if s.Config.ClearWerfLabels {
			global_warnings.GlobalDeprecationWarningLn(context.Background(), "`imageSpec.config.clearWerfLabels` directive is deprecated and no longer has any effect, it will be removed in a future version.")
		}
		imageSpec.ClearWerfLabels = s.Config.ClearWerfLabels
		imageSpec.ClearCmd = s.Config.ClearCmd
		imageSpec.ClearEntrypoint = s.Config.ClearEntrypoint
		imageSpec.ClearUser = s.Config.ClearUser
		imageSpec.ClearWorkingDir = s.Config.ClearWorkingDir

		imageSpec.RemoveLabels = s.Config.RemoveLabels
		imageSpec.RemoveVolumes = s.Config.RemoveVolumes
		imageSpec.RemoveEnv = s.Config.RemoveEnv

		imageSpec.Volumes = s.Config.Volumes
		imageSpec.Labels = s.Config.Labels
		imageSpec.User = s.Config.User
		imageSpec.Cmd = s.Config.Cmd
		imageSpec.Env = s.Config.Env
		imageSpec.Entrypoint = s.Config.Entrypoint
		imageSpec.WorkingDir = s.Config.WorkingDir
		imageSpec.StopSignal = s.Config.StopSignal
		imageSpec.Expose = s.Config.Expose

		imageSpec.Healthcheck = s.Config.Healthcheck
	}

	if s.Manifest != nil {
		imageSpec.ManifestAnnotations = s.Manifest.stringAnnotations()
	}

	return imageSpec
}

type rawImageSpecGlobal struct {
	Author       string                    `yaml:"author,omitempty"`
	ClearHistory bool                      `yaml:"clearHistory,omitempty"`
	Config       *rawImageSpecGlobalConfig `yaml:"config,omitempty"`

	rawMetaBuild *rawMetaBuild `yaml:"-"` // parent

	UnsupportedAttributes map[string]interface{} `yaml:",inline"`
}

type rawImageSpecGlobalConfig struct {
	KeepEssentialWerfLabels bool              `yaml:"keepEssentialWerfLabels,omitempty"`
	ClearWerfLabels         bool              `yaml:"clearWerfLabels,omitempty"` // Deprecated: no longer has any effect.
	RemoveLabels            []string          `yaml:"removeLabels,omitempty"`
	Labels                  map[string]string `yaml:"labels,omitempty"`

	rawImageSpecGlobal *rawImageSpecGlobal `yaml:"-"` // parent

	UnsupportedAttributes map[string]interface{} `yaml:",inline"`
}

func (s *rawImageSpecGlobal) UnmarshalYAML(unmarshal func(interface{}) error) error {
	if parent, ok := parentStack.Peek().(*rawMetaBuild); ok {
		s.rawMetaBuild = parent
	}

	parentStack.Push(s)
	type plain rawImageSpecGlobal
	err := unmarshal((*plain)(s))
	parentStack.Pop()
	if err != nil {
		return err
	}

	if err := checkOverflow(s.UnsupportedAttributes, nil, s.rawMetaBuild.rawMeta.doc); err != nil {
		return err
	}

	return nil
}

func (s *rawImageSpecGlobalConfig) UnmarshalYAML(unmarshal func(interface{}) error) error {
	if parent, ok := parentStack.Peek().(*rawImageSpecGlobal); ok {
		s.rawImageSpecGlobal = parent
	}

	parentStack.Push(s)
	type plain rawImageSpecGlobalConfig
	err := unmarshal((*plain)(s))
	parentStack.Pop()
	if err != nil {
		return err
	}

	if err := checkOverflow(s.UnsupportedAttributes, nil, s.rawImageSpecGlobal.rawMetaBuild.rawMeta.doc); err != nil {
		return err
	}

	return nil
}

func (s *rawImageSpecGlobal) toDirective() *ImageSpec {
	imageSpec := &ImageSpec{rawGlobal: s}
	imageSpec.Author = s.Author
	imageSpec.ClearHistory = s.ClearHistory

	if s.Config != nil {
		imageSpec.KeepEssentialWerfLabels = s.Config.KeepEssentialWerfLabels
		if s.Config.ClearWerfLabels {
			global_warnings.GlobalDeprecationWarningLn(context.Background(), "`meta.build.imageSpec.config.clearWerfLabels` directive is deprecated and no longer has any effect, it will be removed in a future version.")
		}
		imageSpec.ClearWerfLabels = s.Config.ClearWerfLabels
		imageSpec.RemoveLabels = s.Config.RemoveLabels
		imageSpec.Labels = s.Config.Labels
	}

	return imageSpec
}
