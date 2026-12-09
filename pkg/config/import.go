package config

import (
	"fmt"

	"github.com/containerd/containerd/platforms"
)

type Import struct {
	*Export
	From          string
	Before        string
	After         string
	Platform      string
	ExternalImage bool

	raw *rawImport
}

func (c *Import) GetRaw() interface{} {
	return c.raw
}

func (c *Import) validate() error {
	if err := c.Export.validate(); err != nil {
		return err
	}

	switch {
	case c.From == "":
		return newDetailedConfigError("`from: IMAGE_NAME` required for import!", c.raw, c.raw.rawStapelImage.doc)
	case c.Before != "" && c.After != "":
		return newDetailedConfigError("specify only one artifact stage using `before: install|setup` or `after: install|setup` for import!", c.raw, c.raw.rawStapelImage.doc)
	case c.Before == "" && c.After == "":
		return newDetailedConfigError("artifact stage is not specified with `before: install|setup` or `after: install|setup` for import!", c.raw, c.raw.rawStapelImage.doc)
	case c.Before != "" && checkInvalidRelation(c.Before):
		return newDetailedConfigError(fmt.Sprintf("invalid artifact stage `before: %s` for import: expected install or setup!", c.Before), c.raw, c.raw.rawStapelImage.doc)
	case c.After != "" && checkInvalidRelation(c.After):
		return newDetailedConfigError(fmt.Sprintf("invalid artifact stage `after: %s` for import: expected install or setup!", c.After), c.raw, c.raw.rawStapelImage.doc)
	case c.Platform != "" && !isValidPlatform(c.Platform):
		return newDetailedConfigError(fmt.Sprintf("invalid platform `platform: %s` for import: expected os/arch[/variant]!", c.Platform), c.raw, c.raw.rawStapelImage.doc)
	case c.Add == "/" && len(c.IncludePaths) == 0:
		return newDetailedConfigError("`add: '/'` requires not empty includePaths to interpret copy sources unambiguously", c.raw.rawOrigin.configSection(), c.raw.rawOrigin.doc())
	default:
		return nil
	}
}

func checkInvalidRelation(rel string) bool {
	return !(rel == "install" || rel == "setup")
}

func isValidPlatform(platform string) bool {
	_, err := platforms.Parse(platform)
	return err == nil
}
