// services/basalt_pack.go
//
// Model-file selection for the basalt engine (citadel-cli#2613). It accepts the
// same references as ResolveGGUFModel over `.basalt` packs. Only the way a
// split model is named differs: NAME-01.basalt, NAME-02.basalt, ... with no
// total, where the engine is given part 1 and finds the rest itself.
package services

import (
	"fmt"
	"io/fs"
	"os"
	"path"
	"regexp"
	"sort"
	"strings"
)

const basaltPackExt = ".basalt"

var basaltPartRe = regexp.MustCompile(`^(.+)-(\d{2})$`)

// BasaltPackScope returns rel without its extension and part suffix, the form a
// quantization or name is matched against, and whether rel is the file the
// engine loads: a one-file pack or part 1. ok is false when rel is not a pack
// whose path can be passed to the engine.
func BasaltPackScope(rel string) (scope string, first, ok bool) {
	if !strings.HasSuffix(rel, basaltPackExt) || !GGUFRelPattern.MatchString(rel) || path.Clean(rel) != rel {
		return "", false, false
	}
	stem := strings.TrimSuffix(rel, basaltPackExt)
	if m := basaltPartRe.FindStringSubmatch(stem); m != nil {
		return m[1], m[2] == "01", true
	}
	return stem, true, true
}

// SelectBasaltPack picks the one pack among files that name and quant select
// and returns its files, the one to load first. name narrows by path or file
// name unless it is empty. No match is ErrGGUFNotFound, several ErrGGUFAmbiguous.
func SelectBasaltPack(files []string, name, quant string) ([]string, error) {
	packs := map[string][]string{}
	var available []string
	for _, f := range files {
		scope, first, ok := BasaltPackScope(f)
		if !ok {
			continue
		}
		if first {
			available = append(available, f)
		}
		inName := name == "" || strings.HasPrefix(scope, name+"/") ||
			hasNamePrefix(scope, name) || hasNamePrefix(path.Base(scope), name)
		if inName && (quant == "" || HasQuantToken(scope, quant)) {
			packs[scope] = append(packs[scope], f)
		}
	}
	sort.Strings(available)
	ref := name
	if quant != "" {
		ref += ":" + quant
	}
	if len(packs) == 0 {
		return nil, fmt.Errorf("%w: no .basalt pack matches %q; available: %s", ErrGGUFNotFound, ref, listPacks(available))
	}
	if len(packs) > 1 {
		var scopes []string
		for scope := range packs {
			scopes = append(scopes, scope)
		}
		sort.Strings(scopes)
		return nil, fmt.Errorf("%w: %q matches %d packs: %s; send <repo>:<name or quantization>", ErrGGUFAmbiguous, ref, len(packs), listPacks(scopes))
	}
	for _, pack := range packs {
		sort.Strings(pack)
		if _, first, _ := BasaltPackScope(pack[0]); !first {
			return nil, fmt.Errorf("%w: %q has no part 01", ErrGGUFIncomplete, pack[0])
		}
		return pack, nil
	}
	return nil, nil // unreachable: packs has exactly one entry
}

func listPacks(names []string) string {
	if len(names) == 0 {
		return "none"
	}
	if len(names) > ggufListMax {
		return fmt.Sprintf("%s (and %d more)", strings.Join(names[:ggufListMax], ", "), len(names)-ggufListMax)
	}
	return strings.Join(names, ", ")
}

// ResolveBasaltPack resolves ref to the pack file the engine should load, as a
// slash path relative to storeDir: an exact path to a pack (or its part 1), or
// a repo id (through repoFiles), a name, or name:quant. Access goes through
// os.Root, so a symlink leaving the store is refused. Whether every later part
// is present is recorded only inside part 1, so the engine checks that.
func ResolveBasaltPack(storeDir, ref string, repoFiles func(name string) []string) (string, error) {
	name, quant, err := ParseGGUFRef(ref)
	if err != nil {
		return "", err
	}
	root, err := os.OpenRoot(storeDir)
	if err != nil {
		return "", fmt.Errorf("%w: cannot open the model store (pull the model first): %v", ErrGGUFNotFound, err)
	}
	defer root.Close()

	if strings.HasSuffix(name, basaltPackExt) {
		_, first, ok := BasaltPackScope(name)
		if quant != "" || !ok || !first {
			return "", fmt.Errorf("%w: %q (name one pack file, or part 01 of a split pack)", ErrGGUFInvalidRef, ref)
		}
		return name, requireRegularInStore(root, name)
	}

	var pack []string
	if repoFiles != nil {
		if files := repoFiles(name); len(files) > 0 {
			if pack, err = SelectBasaltPack(files, "", quant); err != nil {
				return "", err
			}
		}
	}
	if pack == nil {
		files, err := listBasaltPacks(root)
		if err != nil {
			return "", err
		}
		if pack, err = SelectBasaltPack(files, name, quant); err != nil {
			return "", err
		}
	}
	for _, f := range pack {
		if err := requireRegularInStore(root, f); err != nil {
			return "", err
		}
	}
	return pack[0], nil
}

// listBasaltPacks walks the store for packs, within the GGUF walk's bounds.
func listBasaltPacks(root *os.Root) ([]string, error) {
	var files []string
	seen := 0
	err := fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, werr error) error {
		if werr != nil || p == "." {
			return nil
		}
		if seen++; seen > ggufScanMaxEntries {
			return fmt.Errorf("%w: more than %d entries; give the exact file path", ErrGGUFScanBound, ggufScanMaxEntries)
		}
		if d.IsDir() {
			if strings.HasPrefix(d.Name(), ".") || strings.Count(p, "/") >= ggufScanMaxDepth {
				return fs.SkipDir
			}
			return nil
		}
		files = append(files, p)
		return nil
	})
	return files, err
}
