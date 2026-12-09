package cmd

import (
	"github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/aceteam-ai/citadel-cli/internal/network"
)

// nodeDocumentParseDefault is the heartbeat's provider for the node's default
// document-parse engine and model (citadel-cli#2298): the machine-convergent
// node config dir's document-parse.yaml, read per collection. A missing file is
// no default; a damaged one advertises none too (the DOCUMENT_PARSE job itself
// refuses an unspecific request when the file is damaged, so the heartbeat does
// not name a parser the node would not use).
func nodeDocumentParseDefault() (engine, model string) {
	d, err := config.LoadDocumentParse(network.GetNodeConfigDir())
	if err != nil || d == nil {
		return "", ""
	}
	return d.Default, d.Model
}
