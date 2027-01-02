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
	args, present, err := validateServiceStartExtraArgs(svc.Name, payload)
	if err != nil {
		return svc, false, err
	}
	if !present {
		return svc, false, nil
	}
	if h.resolveKind(svc) != "docker" {
		return svc, false, fmt.Errorf("extra_args requires a compose-backed service %q", svc.Name)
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

// validateServiceStartExtraArgs is read-only so a refused start cannot write
// an embedded compose file or manifest entry during lazy materialization.
func validateServiceStartExtraArgs(name string, payload map[string]string) ([]string, bool, error) {
	raw, present := payload["extra_args"]
	if !present {
		return nil, false, nil
	}
	if _, ok := services.ExtraArgsEnvVarName(name); !ok {
		return nil, true, fmt.Errorf("extra_args is not supported for service %q", name)
	}
	var args []string
	if err := json.Unmarshal([]byte(raw), &args); err != nil || args == nil {
		return nil, true, fmt.Errorf("extra_args must be a JSON list of strings")
	}
	if _, err := services.ValidateExtraArgs(name, args); err != nil {
		return nil, true, err
	}
	return args, true, nil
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
