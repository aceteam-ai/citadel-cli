package jobprivacy

import "fmt"

// VNC_TYPE and VNC_ACTIONS drive desktop input. Their payloads can carry a
// password, verification code, or other text typed on the desktop, so the
// input is execution-only and must not survive in retained diagnostics.
const VNCType = "VNC_TYPE"
const VNCActions = "VNC_ACTIONS"

const VNCTypeTextKey = "text"
const VNCActionsKey = "actions"

// VNCInputField returns the payload field holding desktop input for a VNC job.
// VNC_TYPE carries the literal text directly; VNC_ACTIONS embeds type and
// printable key actions in its action script.
func VNCInputField(kind string) string {
	switch kind {
	case VNCType:
		return VNCTypeTextKey
	case VNCActions:
		return VNCActionsKey
	default:
		return ""
	}
}

func vncInput(kind string, payload map[string]any) (string, any, bool) {
	field := VNCInputField(kind)
	if field == "" {
		return "", nil, false
	}
	value, ok := payload[field]
	return field, value, ok
}

func vncContent(value any) string {
	return fmt.Sprint(value)
}

func vncMetadata(field string, value any) map[string]any {
	content := vncContent(value)
	return map[string]any{
		field + "_length": len(content),
		field + "_sha256": InputDigest(content),
	}
}

func withoutVNCInput(kind string, payload map[string]any) (map[string]any, bool) {
	field, value, ok := vncInput(kind, payload)
	if !ok {
		return payload, false
	}
	out := make(map[string]any, len(payload)+2)
	for key, value := range WithoutPasscode(payload) {
		if key != field {
			out[key] = value
		}
	}
	for key, value := range vncMetadata(field, value) {
		out[key] = value
	}
	return out, true
}

func vncRedactionText(kind string, payload map[string]any) (string, bool) {
	field, value, ok := vncInput(kind, payload)
	if !ok {
		return "", false
	}
	metadata := vncMetadata(field, value)
	return fmt.Sprintf("desktop input details redacted (length=%d sha256=%s)",
		metadata[field+"_length"], metadata[field+"_sha256"]), true
}
