package localmodels

// KeptModel is a model to run in the background: what a detached host is
// started with.
type KeptModel struct {
	Path        string `json:"path"`
	Alias       string `json:"alias"`
	Variant     string `json:"variant"`
	IdleTimeout string `json:"idle_timeout"`
}
