package cmd

import "testing"

func TestLocalModelsInstallCommandIsRegistered(t *testing.T) {
	command, _, err := rootCmd.Find([]string{"local", "models", "engine", "install"})
	if err != nil || command != localModelsEngineInstallCmd {
		t.Fatalf("local models engine install resolved to %v, %v", command, err)
	}
	if variant, err := command.Flags().GetString("variant"); err != nil || variant != "auto" {
		t.Fatalf("default variant = %q, %v", variant, err)
	}
}

func TestLocalModelsRunCommandIsRegistered(t *testing.T) {
	command, _, err := rootCmd.Find([]string{"local", "models", "run", "model.gguf"})
	if err != nil || command != localModelsRunCmd {
		t.Fatalf("local models run resolved to %v, %v", command, err)
	}
}
