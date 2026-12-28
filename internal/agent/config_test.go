package agent

import "testing"

func TestConfigurationPrecedence(t *testing.T) {
	cfg := Config{Controller: "https://flag.example"}
	ApplyFileConfig(&cfg, FileConfig{Controller: "https://file.example", MachineID: "machine", AgentToken: "agent"})
	ApplyKernelCmdline(&cfg, []byte("quiet rebelot.controller=http://cmdline.example rebelot.bootstrap=bootstrap\n"))
	if cfg.Controller != "https://flag.example" {
		t.Fatalf("controller = %q", cfg.Controller)
	}
	if cfg.MachineID != "machine" || cfg.AgentToken != "agent" || cfg.BootstrapToken != "bootstrap" {
		t.Fatalf("unexpected merged config: %+v", cfg)
	}
}

func TestEphemeralConfigRequiresBootstrap(t *testing.T) {
	cfg := Config{Controller: "http://controller.example", WorkDir: t.TempDir()}
	if err := cfg.validate(); err == nil {
		t.Fatal("expected bootstrap validation error")
	}
}
