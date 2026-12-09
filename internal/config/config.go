package config

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"text/template"
	"text/template/parse"

	"go.yaml.in/yaml/v4"
)

type Config struct {
	Nodes []Node `yaml:"nodes"`
}

type Node struct {
	Name          string `yaml:"name"`
	Address       string `yaml:"address"`
	User          string `yaml:"user"`
	SSHKey        string `yaml:"ssh_key"`
	MaxConcurrent int    `yaml:"max_concurrent"`
	Command       string `yaml:"command"`
	TmpDir        string `yaml:"tmp_dir"`
}

func DefaultConfigPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "teleconvert.yaml"
	}
	return filepath.Join(home, ".config", "teleconvert", "teleconvert.yaml")
}

func Load(path string) (*Config, error) {
	if path == "" {
		path = DefaultConfigPath()
	}
	path = expandHome(path)
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	var cfg Config
	if err := yaml.Unmarshal(b, &cfg); err != nil {
		return nil, fmt.Errorf("parse yaml: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	for i := range cfg.Nodes {
		cfg.Nodes[i].SSHKey = expandHome(cfg.Nodes[i].SSHKey)
	}
	return &cfg, nil
}

// Save validates c and atomically writes it to path.
func Save(path string, c *Config) error {
	if path == "" {
		path = DefaultConfigPath()
	}
	path = expandHome(path)
	if err := c.Validate(); err != nil {
		return err
	}
	b, err := yaml.Dump(c, yaml.WithIndent(2), yaml.WithLineWidth(-1))
	if err != nil {
		return fmt.Errorf("encode yaml: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return fmt.Errorf("write config temp: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("replace config: %w", err)
	}
	return nil
}

func (c *Config) Validate() error {
	if len(c.Nodes) == 0 {
		return errors.New("config must contain at least one node")
	}
	seen := make(map[string]struct{}, len(c.Nodes))
	for i, n := range c.Nodes {
		if n.Name == "" {
			return fmt.Errorf("nodes[%d].name is required", i)
		}
		if _, ok := seen[n.Name]; ok {
			return fmt.Errorf("duplicate node name: %s", n.Name)
		}
		seen[n.Name] = struct{}{}
		if n.Address == "" {
			return fmt.Errorf("nodes[%d].address is required", i)
		}
		if n.Command == "" {
			return fmt.Errorf("nodes[%d].command is required", i)
		}
		tmpl, err := template.New("command").Funcs(template.FuncMap{
			"quote": func(s string) string { return s },
		}).Parse(n.Command)
		if err != nil {
			return fmt.Errorf("nodes[%d].command invalid template: %w", i, err)
		}
		var dryRun strings.Builder
		if err := tmpl.Execute(&dryRun, struct {
			Input  string
			Output string
		}{Input: "in", Output: "out"}); err != nil {
			return fmt.Errorf("nodes[%d].command template execution failed: %w", i, err)
		}
		seenFields := make(map[string]bool)
		collectTemplateFields(tmpl.Tree.Root, seenFields)
		if !seenFields["Input"] || !seenFields["Output"] {
			return fmt.Errorf("nodes[%d].command must contain {{.Input}} and {{.Output}} placeholders", i)
		}
		if n.MaxConcurrent <= 0 {
			c.Nodes[i].MaxConcurrent = 1
		}
		if n.TmpDir == "" {
			c.Nodes[i].TmpDir = "/tmp/teleconvert"
		}
	}
	return nil
}

func collectTemplateFields(node parse.Node, seen map[string]bool) {
	if node == nil {
		return
	}
	switch n := node.(type) {
	case *parse.ListNode:
		if n == nil {
			return
		}
		for _, child := range n.Nodes {
			collectTemplateFields(child, seen)
		}
	case *parse.ActionNode:
		collectTemplateFields(n.Pipe, seen)
	case *parse.PipeNode:
		if n == nil {
			return
		}
		for _, decl := range n.Decl {
			collectTemplateFields(decl, seen)
		}
		for _, cmd := range n.Cmds {
			collectTemplateFields(cmd, seen)
		}
	case *parse.CommandNode:
		for _, arg := range n.Args {
			collectTemplateFields(arg, seen)
		}
	case *parse.FieldNode:
		if len(n.Ident) > 0 {
			seen[n.Ident[0]] = true
		}
	case *parse.IfNode:
		collectTemplateFields(n.Pipe, seen)
		collectTemplateFields(n.List, seen)
		collectTemplateFields(n.ElseList, seen)
	case *parse.RangeNode:
		collectTemplateFields(n.Pipe, seen)
		collectTemplateFields(n.List, seen)
		collectTemplateFields(n.ElseList, seen)
	case *parse.WithNode:
		collectTemplateFields(n.Pipe, seen)
		collectTemplateFields(n.List, seen)
		collectTemplateFields(n.ElseList, seen)
	case *parse.TemplateNode:
		collectTemplateFields(n.Pipe, seen)
	}
}

func IsLocalAddress(addr string) bool {
	a := strings.ToLower(strings.TrimSpace(addr))
	if a == "" {
		return false
	}
	host := a
	if h, _, err := net.SplitHostPort(a); err == nil {
		host = h
	} else if strings.HasPrefix(a, "[") && strings.HasSuffix(a, "]") {
		host = a[1 : len(a)-1]
	} else if strings.HasPrefix(a, "::1:") {
		return true
	}
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

func expandHome(p string) string {
	if p == "" {
		return p
	}
	if !strings.HasPrefix(p, "~/") {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return p
	}
	return filepath.Join(home, p[2:])
}
