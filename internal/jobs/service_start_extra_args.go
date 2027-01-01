package jobs

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/aceteam-ai/citadel-cli/services"
	"gopkg.in/yaml.v3"
)

// applyServiceStartExtraArgs accepts a JSON list in the string-valued job
// payload. An absent key leaves the manifest alone; an empty list clears it.
func (h *ServiceHandler) applyServiceStartExtraArgs(svc manifestService, payload map[string]string) (manifestService, bool, error) {
	raw, present := payload["extra_args"]
	if !present {
		return svc, false, nil
	}
	if _, ok := services.ExtraArgsEnvVarName(svc.Name); !ok {
		return svc, false, fmt.Errorf("extra_args is not supported for service %q", svc.Name)
	}
	if h.resolveKind(svc) != "docker" {
		return svc, false, fmt.Errorf("extra_args requires a compose-backed service %q", svc.Name)
	}
	var args []string
	if err := json.Unmarshal([]byte(raw), &args); err != nil || args == nil {
		return svc, false, fmt.Errorf("extra_args must be a JSON list of strings")
	}
	if _, err := services.ValidateExtraArgs(svc.Name, args); err != nil {
		return svc, false, err
	}
	if slices.Equal(svc.ExtraArgs, args) {
		return svc, false, nil
	}
	if err := h.setServiceExtraArgsInManifestFile(svc.Name, args); err != nil {
		return svc, false, fmt.Errorf("persist extra_args: %w", err)
	}
	svc.ExtraArgs = args
	return svc, true, nil
}

// setServiceExtraArgsInManifestFile updates only the selected service entry,
// preserving manifest fields that the service handler does not model.
func (h *ServiceHandler) setServiceExtraArgsInManifestFile(name string, args []string) error {
	path := filepath.Join(h.ConfigDir, "citadel.yaml")
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return err
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return fmt.Errorf("unexpected manifest structure")
	}
	root := doc.Content[0]
	var serviceList *yaml.Node
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value == "services" {
			serviceList = root.Content[i+1]
			break
		}
	}
	if serviceList == nil || serviceList.Kind != yaml.SequenceNode {
		return fmt.Errorf("service %q not found in manifest", name)
	}
	for _, item := range serviceList.Content {
		if item.Kind != yaml.MappingNode {
			continue
		}
		for i := 0; i+1 < len(item.Content); i += 2 {
			if item.Content[i].Value == "name" && item.Content[i+1].Value == name {
				setManifestStringListField(item, "extra_args", args)
				var buf bytes.Buffer
				enc := yaml.NewEncoder(&buf)
				enc.SetIndent(2)
				if err := enc.Encode(&doc); err != nil {
					return err
				}
				if err := enc.Close(); err != nil {
					return err
				}
				return h.writeManifestBytes(path, buf.Bytes())
			}
		}
	}
	return fmt.Errorf("service %q not found in manifest", name)
}
