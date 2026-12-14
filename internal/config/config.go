package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/nobl9/govy/pkg/govy"
	"github.com/nobl9/govy/pkg/rules"

	"github.com/nieomylnieja/gitsync/internal/diff"
)

const defaultRef = "origin/main"

type Config struct {
	StorePath    string        `json:"storePath,omitempty"`
	Root         *Repository   `json:"root"`
	Ignore       []*IgnoreRule `json:"ignore,omitempty"`
	Repositories []*Repository `json:"syncRepositories"`
	SyncPaths    []*SyncedPath `json:"syncPaths"`

	path              string
	resolvedStorePath string
}

func (c *Config) GetPath() string {
	return c.path
}

func (c *Config) GetStorePath() string {
	return c.resolvedStorePath
}

type Repository struct {
	Name string `json:"name"`
	URL  string `json:"url"`
	Ref  string `json:"ref,omitempty"`

	path       string
	defaultRef string
}

func (r *Repository) GetPath() string {
	return r.path
}

func (r *Repository) GetRef() string {
	if r.Ref != "" {
		return r.Ref
	}
	return r.defaultRef
}

type SyncedPath struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

type IgnoreRule struct {
	RepositoryName *string     `json:"repositoryName,omitempty"`
	FileName       *string     `json:"fileName,omitempty"`
	Regex          []string    `json:"regex,omitempty"`
	Hunks          []diff.Hunk `json:"hunks,omitempty"`
}

func ReadConfig(configPath string) (*Config, error) {
	// #nosec G304
	f, err := os.Open(configPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read config file: %w", err)
	}
	defer func() { _ = f.Close() }()
	var config Config
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	if err = dec.Decode(&config); err != nil {
		return nil, fmt.Errorf("failed to unmarshal JSON config: %w", err)
	}
	if err = config.validate(); err != nil {
		return nil, fmt.Errorf("config validation failed: %w", err)
	}
	if err = config.setDefaults(); err != nil {
		return nil, fmt.Errorf("failed to set default values: %w", err)
	}
	config.path = configPath
	return &config, nil
}

func (c *Config) Save() error {
	f, err := os.Create(c.path)
	if err != nil {
		return fmt.Errorf("failed to open/create config file: %w", err)
	}
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	if err = enc.Encode(c); err != nil {
		return fmt.Errorf("failed to save config: %w", err)
	}
	return nil
}

func (c *Config) setDefaults() error {
	if c.StorePath == "" {
		if xdgConfigHome, ok := os.LookupEnv("XDG_DATA_HOME"); ok {
			c.resolvedStorePath = filepath.Join(xdgConfigHome, "gitsync")
		} else {
			c.resolvedStorePath = os.ExpandEnv(filepath.Join("$HOME", ".local", "share", "gitsync"))
		}
	} else {
		c.resolvedStorePath = os.ExpandEnv(c.StorePath)
	}
	if strings.HasPrefix(c.resolvedStorePath, "~") {
		home, err := os.UserHomeDir()
		if err != nil {
			return fmt.Errorf("failed to get user home directory: %w", err)
		}
		c.resolvedStorePath = filepath.Join(home, c.resolvedStorePath[2:])
	}
	for _, repo := range c.Repositories {
		repo.path = filepath.Join(c.GetStorePath(), repo.Name)
		if repo.Ref == "" {
			repo.defaultRef = defaultRef
		}
	}
	c.Root.path = filepath.Join(c.GetStorePath(), c.Root.Name)
	if c.Root.Ref == "" {
		c.Root.defaultRef = defaultRef
	}
	return nil
}

var syncedPathValidation = govy.New(
	govy.For(func(s SyncedPath) string { return s.Name }).
		Required(),
	govy.For(func(s SyncedPath) string { return s.Path }).
		Required(),
)

var repositoryValidation = govy.New(
	govy.For(func(r Repository) string { return r.Name }).
		Required(),
	govy.For(func(r Repository) string { return r.URL }).
		Required().
		Rules(rules.StringURL()),
	govy.For(func(r Repository) string { return r.Ref }).
		OmitEmpty().
		Rules(rules.StringGitRef()),
)

var ignoreRuleValidation = govy.New(
	govy.ForSlice(func(i *IgnoreRule) []string { return i.Regex }).
		RulesForEach(rules.StringRegexp()),
	govy.For(govy.GetSelf[*IgnoreRule]()).
		Rules(rules.OneOfProperties(map[string]func(parent *IgnoreRule) any{
			"regex": func(i *IgnoreRule) any { return i.Regex },
			"hunks": func(i *IgnoreRule) any { return i.Hunks },
		})),
)

var configValidation = govy.New(
	govy.For(func(c Config) string { return c.StorePath }).
		OmitEmpty().
		Rules(rules.StringFilePath()),
	govy.ForPointer(func(c Config) *Repository { return c.Root }).
		Required().
		Include(repositoryValidation),
	govy.ForSlice(func(c Config) []*Repository { return c.Repositories }).
		Rules(
			rules.SliceMinLength[[]*Repository](1),
			rules.SliceUnique(func(r *Repository) string { return r.Name }),
		).
		IncludeForEach(repositoryValidation),
	govy.ForSlice(func(c Config) []*SyncedPath { return c.SyncPaths }).
		Rules(
			rules.SliceMinLength[[]*SyncedPath](1),
			rules.SliceUnique(func(s *SyncedPath) string { return s.Path }),
		).
		IncludeForEach(syncedPathValidation),
	govy.ForSlice(func(c Config) []*IgnoreRule { return c.Ignore }).
		IncludeForEach(ignoreRuleValidation),
	govy.For(govy.GetSelf[Config]()).
		Rules(govy.NewRule(func(c Config) error {
			// Validate unique repository names across Root and Repositories
			seen := make(map[string]struct{})
			if c.Root != nil {
				seen[c.Root.Name] = struct{}{}
			}
			for _, repo := range c.Repositories {
				if _, exists := seen[repo.Name]; exists {
					return fmt.Errorf("repository name '%s' is not unique", repo.Name)
				}
				seen[repo.Name] = struct{}{}
			}
			return nil
		})),
)

func (c *Config) validate() error {
	return configValidation.Validate(*c)
}
