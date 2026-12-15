package config

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

// BootstrapConfig holds static startup configuration loaded from mineclaw.yaml and CLI flags.
type BootstrapConfig struct {
	ServerURL            string            `yaml:"server_url"`
	APIKey               string            `yaml:"api_key"`
	VerifySSL            bool              `yaml:"verify_ssl"`
	DataDir              string            `yaml:"data_dir"`
	WorkerID             string            `yaml:"worker_id"`
	WorkerName           string            `yaml:"worker_name"`
	MachineID            string            `yaml:"machine_id"`
	ListenHost           string            `yaml:"listen_host"`
	ListenPort           int               `yaml:"listen_port"`
	HeartbeatIntervalSec int               `yaml:"heartbeat_interval_sec"`
	RelayWorkers         int               `yaml:"relay_workers"`
	EncryptionKey        string            `yaml:"encryption_key"`
	Defaults             map[string]string `yaml:"defaults"`
}

// LoadBootstrap reads an optional YAML config file and applies defaults.
func LoadBootstrap(path string) (*BootstrapConfig, error) {
	cfg := &BootstrapConfig{
		DataDir:              "./data",
		WorkerName:           "Mineclaw Agent",
		ListenHost:           "0.0.0.0",
		HeartbeatIntervalSec: 30,
		RelayWorkers:         4,
		Defaults:             map[string]string{},
	}
	if strings.TrimSpace(path) != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("config: read %q: %w", path, err)
		}
		if err := yaml.Unmarshal(raw, cfg); err != nil {
			return nil, fmt.Errorf("config: parse YAML %q: %w", path, err)
		}
	}
	if cfg.Defaults == nil {
		cfg.Defaults = map[string]string{}
	}
	return cfg, nil
}

// Validate checks required bootstrap parameters.
func (b *BootstrapConfig) Validate() error {
	if strings.TrimSpace(b.ServerURL) == "" {
		return errors.New("config: server_url is required (set in YAML or --server)")
	}
	if strings.TrimSpace(b.APIKey) == "" {
		return errors.New("config: api_key is required (set in YAML or --api-key)")
	}
	if strings.TrimSpace(b.DataDir) == "" {
		b.DataDir = "./data"
	}
	return nil
}
