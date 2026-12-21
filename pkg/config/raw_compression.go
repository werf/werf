package config

import "github.com/werf/werf/v3/pkg/image"

type rawCompression struct {
	Format string `yaml:"format,omitempty"`
	Level  *int   `yaml:"level,omitempty"`
}

func (c *rawCompression) UnmarshalYAML(unmarshal func(interface{}) error) error {
	var source *doc
	switch parent := parentStack.Peek().(type) {
	case *rawMetaBuild:
		source = parent.rawMeta.doc
	case *rawStapelImage:
		source = parent.doc
	case *rawImageFromDockerfile:
		source = parent.doc
	}

	// yaml.v2 truncates fractional numbers decoded into int and treats null as an absent field.
	var fields map[string]any
	if err := unmarshal(&fields); err != nil {
		return err
	}
	if value, exists := fields["format"]; exists {
		format, ok := value.(string)
		if !ok || format == "" {
			return newDetailedConfigError("compression format must be a non-empty string", fields, source)
		}
		c.Format = format
		delete(fields, "format")
	}
	if value, exists := fields["level"]; exists {
		if number, ok := value.(float64); ok && number == float64(int(number)) {
			value = int(number)
		}
		level, ok := value.(int)
		if !ok {
			return newDetailedConfigError("compression level must be an integer", fields, source)
		}
		c.Level = &level
		delete(fields, "level")
	}
	if err := checkOverflow(fields, nil, source); err != nil {
		return err
	}
	if err := c.toDirective().Validate(); err != nil {
		return newDetailedConfigError("invalid `compression`: "+err.Error(), c, source)
	}
	return nil
}

func (c *rawCompression) toDirective() image.LayerCompression {
	if c == nil {
		return image.LayerCompression{}
	}
	return image.LayerCompression{Format: c.Format, Level: c.Level}
}
