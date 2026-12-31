package jobprivacy

// PasscodeKey is the job payload field carrying the node passcode
// (jobs.ShellPasscodePayloadKey). It authorizes one job and is never retained.
const PasscodeKey = "passcode"

// PINKey is the COBROWSE_SESSION start field carrying the secret that unlocks
// a persistent profile. Since #820 that secret must be an at-rest passphrase,
// so it is treated exactly like the passcode: never retained.
const PINKey = "pin"

// BytesKey is the COBROWSE_SESSION stage_file field carrying a user's file as
// base64 (citadel-cli#1721). It is the user's data, up to tens of megabytes, so
// it is dropped from every retained copy like a credential: it must never land
// in a dead-letter entry, a log line or a rendered job.
const BytesKey = "bytes_b64"

// JITConfigKey is the field name of a single-use CI runner config
// (citadel-cli#1536). The node receives it from the runner broker over its
// own request, never in a job payload; it is listed here so that if a payload
// ever carries one, it is dropped from every retained copy like a credential.
const JITConfigKey = "encoded_jit_config"

// SealedUnlockKey and SealedShareKey are the COBROWSE_SESSION start fields
// carrying the sealed browser PIN and the sealed platform share
// (citadel-cli#2595). They are ciphertext, but they are still dropped from
// every retained copy so an envelope never lands in a dead letter, log line
// or rendered job.
const (
	SealedUnlockKey = "sealed_unlock"
	SealedShareKey  = "sealed_share"
)

// DatasetURLKey is the FINETUNE_START field naming the training data to
// download (citadel-cli#1093). It is usually a presigned URL whose query
// string is a credential, so it is dropped from every retained copy.
const DatasetURLKey = "dataset_url"

// secretKeys are the payload fields dropped from every retained copy (DLQ
// entries, logs, Job JSON and fmt renderings), for every job type.
var secretKeys = [...]string{PasscodeKey, PINKey, BytesKey, JITConfigKey, SealedUnlockKey, SealedShareKey, DatasetURLKey}

// HasPasscode reports whether payload carries a passcode or pin field.
func HasPasscode(payload map[string]any) bool {
	for _, k := range secretKeys {
		if _, ok := payload[k]; ok {
			return true
		}
	}
	return false
}

// WithoutPasscode returns payload without its passcode and pin fields. The
// input is not modified; a payload with neither is returned unchanged.
func WithoutPasscode(payload map[string]any) map[string]any {
	if !HasPasscode(payload) {
		return payload
	}
	out := make(map[string]any, len(payload))
	for k, v := range payload {
		if !isSecretKey(k) {
			out[k] = v
		}
	}
	return out
}

func isSecretKey(k string) bool {
	for _, s := range secretKeys {
		if k == s {
			return true
		}
	}
	return false
}

// redactPasscode removes a reflected passcode or pin value from text.
func redactPasscode(payload map[string]any, text string) string {
	for _, k := range secretKeys {
		if v, ok := payload[k].(string); ok && v != "" {
			text = replaceAll(text, v)
		}
	}
	return text
}
