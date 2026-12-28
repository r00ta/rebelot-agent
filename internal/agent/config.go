package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// FileConfig is the persistent deployed-machine configuration. Its absence
// selects ephemeral bootstrap from the kernel command line.
type FileConfig struct {
	Controller string `json:"controller"`
	MachineID  string `json:"machine_id"`
	AgentToken string `json:"agent_token"`
}

// persistInstalledConfig atomically installs the resident agent identity in a root filesystem.
func persistInstalledConfig(root string, cfg FileConfig) error {
	path := filepath.Join(root, "etc", "rebelot", "agent.json")
	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return fmt.Errorf("create installed agent config directory: %w", err)
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("encode installed agent config: %w", err)
	}
	file, err := os.CreateTemp(directory, ".agent.json-*")
	if err != nil {
		return fmt.Errorf("create installed agent config: %w", err)
	}
	temporaryPath := file.Name()
	closed := false
	defer func() {
		if !closed {
			_ = file.Close()
		}
		_ = os.Remove(temporaryPath)
	}()
	if err := file.Chmod(0o600); err != nil {
		return fmt.Errorf("set installed agent config mode: %w", err)
	}
	if _, err := file.Write(data); err != nil {
		return fmt.Errorf("write installed agent config: %w", err)
	}
	if err := file.Sync(); err != nil {
		return fmt.Errorf("sync installed agent config: %w", err)
	}
	if err := file.Close(); err != nil {
		closed = true
		return fmt.Errorf("close installed agent config: %w", err)
	}
	closed = true
	if err := os.Rename(temporaryPath, path); err != nil {
		return fmt.Errorf("install installed agent config: %w", err)
	}
	parent, err := os.Open(directory)
	if err != nil {
		return fmt.Errorf("open installed agent config directory: %w", err)
	}
	if err := parent.Sync(); err != nil {
		_ = parent.Close()
		return fmt.Errorf("sync installed agent config directory: %w", err)
	}
	if err := parent.Close(); err != nil {
		return fmt.Errorf("close installed agent config directory: %w", err)
	}
	return nil
}

// Config contains the process configuration after file, environment/flag and
// kernel-command-line values have been combined.
type Config struct {
	Controller     string
	BootstrapToken string
	MachineID      string
	AgentToken     string
	WorkDir        string
	RetryInterval  time.Duration
	RequestTimeout time.Duration
	StepTimeout    time.Duration
	// HeartbeatInterval is the time between heartbeats; zero disables them.
	HeartbeatInterval time.Duration
	OutputLimit       int
}

// LoadFileConfig reads persistent configuration; a missing file is empty config.
func LoadFileConfig(path string) (FileConfig, error) {
	var cfg FileConfig
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return cfg, nil
	}
	if err != nil {
		return cfg, fmt.Errorf("read agent config: %w", err)
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return cfg, fmt.Errorf("parse agent config %s: %w", path, err)
	}
	return cfg, nil
}

// ApplyFileConfig fills values not already set by flags or environment.
func ApplyFileConfig(cfg *Config, file FileConfig) {
	if cfg.Controller == "" {
		cfg.Controller = file.Controller
	}
	if cfg.MachineID == "" {
		cfg.MachineID = file.MachineID
	}
	if cfg.AgentToken == "" {
		cfg.AgentToken = file.AgentToken
	}
}

// ApplyKernelCmdline fills ephemeral values from rebelot.* boot arguments.
func ApplyKernelCmdline(cfg *Config, data []byte) {
	for _, field := range strings.Fields(string(data)) {
		key, value, ok := strings.Cut(field, "=")
		if !ok {
			continue
		}
		switch key {
		case "rebelot.controller":
			if cfg.Controller == "" {
				cfg.Controller = value
			}
		case "rebelot.bootstrap":
			if cfg.BootstrapToken == "" {
				cfg.BootstrapToken = value
			}
		}
	}
}

func (c Config) validate() error {
	if c.Controller == "" {
		return errors.New("controller is required (config, flag, environment, or rebelot.controller=)")
	}
	u, err := url.Parse(c.Controller)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil {
		return errors.New("controller must be an absolute http:// or https:// URL without user information")
	}
	if c.MachineID == "" && c.BootstrapToken == "" {
		return errors.New("bootstrap token is required when machine config is absent (rebelot.bootstrap=)")
	}
	if c.MachineID != "" && c.AgentToken == "" {
		return errors.New("agent token is required with a configured machine ID")
	}
	if c.MachineID == "" && c.AgentToken != "" {
		return errors.New("machine ID is required with an agent token")
	}
	if c.WorkDir == "" {
		return errors.New("work directory is required")
	}
	return nil
}
