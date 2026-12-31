package cmd

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

var desktopCmd = &cobra.Command{Use: "desktop", Short: "Manage desktop sharing"}
var desktopVirtualCmd = &cobra.Command{
	Use: "virtual on|off", Short: "Opt in to a virtual desktop on headless Linux",
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if args[0] != "on" && args[0] != "off" {
			return fmt.Errorf("expected on or off")
		}
		return setDesktopVirtual(nodeConfigDirFn(), args[0] == "on")
	},
}

func init() {
	rootCmd.AddCommand(desktopCmd)
	desktopCmd.AddCommand(desktopVirtualCmd)
}

func setDesktopVirtual(dir string, enabled bool) error {
	path := filepath.Join(dir, "config.yaml")
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read device config: %w", err)
	}
	var values map[string]interface{}
	if err := yaml.Unmarshal(data, &values); err != nil {
		return fmt.Errorf("parse device config: %w", err)
	}
	if values == nil {
		return fmt.Errorf("device config is empty")
	}
	values["desktop_virtual"] = enabled
	out, err := yaml.Marshal(values)
	if err != nil {
		return err
	}
	return writeConfigFileAtomic(path, out)
}
