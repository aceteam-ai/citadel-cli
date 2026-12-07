// Package docparse is the one node-facing contract for document parsing
// (citadel-cli#2298, slice 1): a page image or PDF page goes in, Markdown plus
// a structured block list plus page metadata comes out, whichever
// document-parse engine produced it.
//
// Which engines parse documents is decided by the engine registry
// (internal/engine): an engine declares Role = RoleDocumentParse and a native
// OutputFormat there. This package owns only the request/response shape, the
// Backend interface an engine adapter implements, and the bounds every call
// shares. An adapter for an engine whose native output differs from the
// contract (Unlimited-OCR's region markers, Granite Docling's DocLang) maps it
// into the contract and says honestly, through Response.Degraded, where it
// could not.
//
// Nothing calls this package yet: no job type or route is wired to it. The
// UnlimitedOCR and GraniteDocling adapters (citadel-cli#2298, slices 1 and 2)
// sit behind the same Backend interface, and slice 3 adds node-default and
// per-request selection (Set.Parse already validates a named engine against
// the registry, but with several backends installed and no engine named it
// refuses instead of picking a default).
//
// Bounds: input is capped at MaxInputBytes, an engine's output at
// MaxOutputBytes and MaxBlocks, and every call runs under a deadline (the
// caller's, or DefaultTimeout when the context has none).
package docparse
