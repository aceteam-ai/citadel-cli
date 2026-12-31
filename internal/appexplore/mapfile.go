package appexplore

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
)

// MapVersion is the map.json format version.
const MapVersion = "1"

type mapElement struct {
	Key    string `json:"key"`
	Role   string `json:"role"`
	Secure bool   `json:"secure,omitempty"`
	Status string `json:"status"`
}

type mapScreen struct {
	ID          string       `json:"id"`
	Fingerprint string       `json:"fingerprint"`
	Screenshot  string       `json:"screenshot,omitempty"`
	Elements    []mapElement `json:"elements"`
}

type mapApp struct {
	BundleID string `json:"bundle_id"`
	Platform string `json:"platform"`
}

type mapRun struct {
	Stop         string `json:"stop"`
	Steps        int    `json:"steps"`
	ChooserCalls int    `json:"chooser_calls"`
}

type mapFile struct {
	Version string      `json:"version"`
	App     mapApp      `json:"app"`
	Run     mapRun      `json:"run"`
	Screens []mapScreen `json:"screens"`
	Edges   []edge      `json:"edges"`
	Events  []event     `json:"events"`
}

// buildMap assembles the map with every list in a canonical order. It holds
// no time or other run-varying value, so the same app explored the same way
// yields the same bytes.
func (r *run) buildMap(stop string) mapFile {
	m := mapFile{
		Version: MapVersion,
		App:     mapApp{BundleID: r.cfg.Profile.BundleID, Platform: r.cfg.Profile.Platform},
		Run:     mapRun{Stop: stop, Steps: r.steps, ChooserCalls: r.calls},
		Screens: []mapScreen{},
		Edges:   []edge{},
		Events:  []event{},
	}
	// Element keys contain identifiers and labels. Give each screen stable
	// opaque keys before adding edges and events to the artifact.
	mapKeys := make(map[string]map[string]string, len(r.screens.records))
	for _, s := range r.screens.records {
		ms := mapScreen{ID: s.id, Fingerprint: s.screen.Hash, Screenshot: s.shot, Elements: []mapElement{}}
		mapKeys[s.id] = make(map[string]string, len(s.status))
		for i, k := range sortedKeys(s.status) {
			e := s.info[k]
			key := "e" + strconv.Itoa(i+1)
			mapKeys[s.id][k] = key
			ms.Elements = append(ms.Elements, mapElement{
				Key: key, Role: e.Role, Secure: e.Secure, Status: s.status[k],
			})
		}
		m.Screens = append(m.Screens, ms)
	}
	sort.Slice(m.Screens, func(i, j int) bool { return m.Screens[i].ID < m.Screens[j].ID })
	for e := range r.edges {
		e.Element = mapKeys[e.From][e.Element]
		m.Edges = append(m.Edges, e)
	}
	for _, e := range r.events {
		if e.Element != "" {
			e.Element = mapKeys[e.Screen][e.Element]
		}
		m.Events = append(m.Events, e)
	}
	sort.Slice(m.Edges, func(i, j int) bool {
		a, b := m.Edges[i], m.Edges[j]
		if a.From != b.From {
			return a.From < b.From
		}
		if a.Element != b.Element {
			return a.Element < b.Element
		}
		if a.Action != b.Action {
			return a.Action < b.Action
		}
		return a.To < b.To
	})
	sort.SliceStable(m.Events, func(i, j int) bool {
		a, b := m.Events[i], m.Events[j]
		if a.Step != b.Step {
			return a.Step < b.Step
		}
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		if a.Screen != b.Screen {
			return a.Screen < b.Screen
		}
		if a.Element != b.Element {
			return a.Element < b.Element
		}
		return a.Detail < b.Detail
	})
	return m
}

// canonicalJSON renders v with every object's keys in sorted order.
func canonicalJSON(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var generic any
	if err := dec.Decode(&generic); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(generic); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (r *run) writeMap(stop string) (string, error) {
	data, err := canonicalJSON(r.buildMap(stop))
	if err != nil {
		return "", fmt.Errorf("appexplore: encode map: %w", err)
	}
	path := filepath.Join(r.cfg.RunDir, "map.json")
	if err := writeFileAtomic(path, data); err != nil {
		return "", err
	}
	return path, nil
}

// writeFileAtomic writes an owner-only file through a temporary file in the
// same directory.
func writeFileAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return fmt.Errorf("appexplore: write %s: %w", filepath.Base(path), err)
	}
	name := tmp.Name()
	_, werr := tmp.Write(data)
	if serr := tmp.Sync(); werr == nil {
		werr = serr
	}
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Chmod(name, 0o600)
	}
	if werr == nil {
		werr = os.Rename(name, path)
	}
	if werr != nil {
		_ = os.Remove(name)
		return fmt.Errorf("appexplore: write %s: %w", filepath.Base(path), werr)
	}
	return nil
}
