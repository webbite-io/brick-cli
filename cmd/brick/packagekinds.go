package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// --- Package kinds: how to present each kind of package ---
//
// A package is a folder in Brick that an app owns as one document (a Webbite
// Write document is the first kind, "writer.doc"). The sync engine shows one
// as a small pointer file (see pointer.go) and never walks into it. Nothing
// here, nor anywhere else in the client, is specific to one kind: what differs
// between kinds — the pointer file's extension and the words used for one —
// comes from brick-api's registry, GET /package-kinds, cached on disk per
// account.
//
// Correctness never depends on the registry: a kind it doesn't list (a new
// kind, or a registry that can't be reached) still syncs, moves and opens as a
// package, with the fallback extension and generic words. A failed fetch
// never fails or holds up a sync pass; only names and words wait for it.

// fallbackPointerExt is the pointer extension for a kind the registry doesn't
// list. brick-api refuses it as any kind's own extension.
const fallbackPointerExt = ".webbite"

// packageKindsMaxAge is how long a fetched registry is trusted before the
// next pass fetches it again.
const packageKindsMaxAge = time.Hour

// packageKindsRetryAfter rate-limits fetches forced by meeting a kind not in
// the cache (or by a failed fetch), so a kind the registry genuinely doesn't
// list doesn't cost a request on every pass.
const packageKindsRetryAfter = time.Minute

// packageKindsFetchTimeout bounds one registry fetch: names can wait, a sync
// pass shouldn't.
const packageKindsFetchTimeout = 10 * time.Second

// packageKind is one registry entry: the client-safe part of brick-api's
// PACKAGE_APPS entry for a kind. Every field but Kind is optional.
type packageKind struct {
	Kind         string              `json:"kind"`
	App          string              `json:"app,omitempty"`
	Noun         string              `json:"noun,omitempty"`
	NounPlural   string              `json:"nounPlural,omitempty"`
	PointerExt   string              `json:"pointerExt,omitempty"`
	Icon         string              `json:"icon,omitempty"`
	OpenLabel    string              `json:"openLabel,omitempty"`
	AppURL       string              `json:"appUrl,omitempty"`
	Download     *packageKindLink    `json:"download,omitempty"`
	Exports      []packageKindLink   `json:"exports,omitempty"`
	Imports      *packageKindImports `json:"imports,omitempty"`
	ShowContents bool                `json:"showContents"`
}

type packageKindLink struct {
	Ext   string `json:"ext"`
	Label string `json:"label,omitempty"`
	URL   string `json:"url,omitempty"`
}

type packageKindImports struct {
	Exts  []string `json:"exts"`
	Label string   `json:"label,omitempty"`
	URL   string   `json:"url,omitempty"`
}

// packageKindsCache is GET /package-kinds' body, plus when it was fetched;
// also the on-disk cache's format.
type packageKindsCache struct {
	Version   string        `json:"version"`
	Data      []packageKind `json:"data"`
	FetchedAt time.Time     `json:"fetchedAt,omitempty"`
}

// packageKinds is one account's registry: cached on disk, refreshed from the
// Storage API. A nil *packageKinds is valid and knows no kinds, so every
// lookup falls back to the defaults.
type packageKinds struct {
	sc        *storageClient
	cachePath string // "" = no disk cache

	mu          sync.Mutex
	cache       packageKindsCache
	byKind      map[string]packageKind
	lastAttempt time.Time // last fetch attempted by this process, zero = none yet
}

var (
	packageKindsMu    sync.Mutex
	packageKindsByAcc = map[string]*packageKinds{}
)

// packageKindsFor returns the process-wide registry for sc's account, loading
// its disk cache the first time. Shared so the sync engine and the agent see
// the same names.
func packageKindsFor(sc *storageClient) *packageKinds {
	if sc == nil {
		return nil
	}
	packageKindsMu.Lock()
	defer packageKindsMu.Unlock()
	if r, ok := packageKindsByAcc[sc.accountID]; ok {
		return r
	}
	r := &packageKinds{sc: sc}
	if dir, err := configDir(); err == nil && sc.accountID != "" {
		r.cachePath = filepath.Join(dir, fmt.Sprintf("package-kinds-%s.json", sc.accountID))
		if data, err := os.ReadFile(r.cachePath); err == nil {
			var c packageKindsCache
			if json.Unmarshal(data, &c) == nil {
				r.setLocked(c)
			}
		}
	}
	packageKindsByAcc[sc.accountID] = r
	return r
}

func (r *packageKinds) setLocked(c packageKindsCache) {
	r.cache = c
	r.byKind = make(map[string]packageKind, len(c.Data))
	for _, k := range c.Data {
		if k.Kind != "" {
			r.byKind[k.Kind] = k
		}
	}
}

func (r *packageKinds) lookup(kind string) (packageKind, bool) {
	if r == nil {
		return packageKind{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	k, ok := r.byKind[kind]
	return k, ok
}

// version is the cached registry's version, "" when there is none.
func (r *packageKinds) version() string {
	if r == nil {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cache.Version
}

// ext is the pointer extension for kind: its registry entry's, or the
// fallback for a kind the registry doesn't list.
func (r *packageKinds) ext(kind string) string {
	if k, ok := r.lookup(kind); ok && validPointerExt(k.PointerExt) {
		return k.PointerExt
	}
	return fallbackPointerExt
}

// noun is what one package of kind is called ("document"), or "item".
func (r *packageKinds) noun(kind string) string {
	if k, ok := r.lookup(kind); ok && k.Noun != "" {
		return k.Noun
	}
	return "item"
}

// nounTitle is noun with its first letter capitalised, to start a sentence.
func (r *packageKinds) nounTitle(kind string) string {
	n := r.noun(kind)
	return strings.ToUpper(n[:1]) + n[1:]
}

// appURL fills kind's appUrl template for nodeID, for a node response that
// carries no resolved appUrl of its own. "" when there is no template.
func (r *packageKinds) appURL(kind, nodeID string) string {
	k, ok := r.lookup(kind)
	if !ok || k.AppURL == "" {
		return ""
	}
	u := strings.ReplaceAll(k.AppURL, "{nodeId}", nodeID)
	if r.sc != nil {
		u = strings.ReplaceAll(u, "{accountId}", r.sc.accountID)
	}
	return u
}

// validPointerExt accepts what brick-api's startup validation accepts: a dot
// and something after it, usable in a file name.
func validPointerExt(ext string) bool {
	return len(ext) > 1 && ext[0] == '.' && validLocalName(ext)
}

// refreshIfStale fetches the registry when this process hasn't yet (so once
// at startup) or the cached copy is older than packageKindsMaxAge, and
// reports whether the registry's version changed.
func (r *packageKinds) refreshIfStale(ctx context.Context) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	stale := r.lastAttempt.IsZero() || time.Since(r.cache.FetchedAt) > packageKindsMaxAge
	if !stale || time.Since(r.lastAttempt) < packageKindsRetryAfter {
		r.mu.Unlock()
		return false
	}
	r.mu.Unlock()
	return r.refresh(ctx)
}

// ensureKnown fetches the registry again when any of kinds is missing from
// it (at most once per packageKindsRetryAfter), and reports whether the
// registry's version changed.
func (r *packageKinds) ensureKnown(ctx context.Context, kinds map[string]bool) bool {
	if r == nil || len(kinds) == 0 {
		return false
	}
	r.mu.Lock()
	missing := false
	for k := range kinds {
		if _, ok := r.byKind[k]; !ok {
			missing = true
			break
		}
	}
	recent := !r.lastAttempt.IsZero() && time.Since(r.lastAttempt) < packageKindsRetryAfter
	r.mu.Unlock()
	if !missing || recent {
		return false
	}
	return r.refresh(ctx)
}

// refresh fetches the registry now, and reports whether its version changed.
// A failure leaves the cached copy as it was.
func (r *packageKinds) refresh(ctx context.Context) bool {
	r.mu.Lock()
	r.lastAttempt = time.Now()
	r.mu.Unlock()

	fetched, err := r.fetch(ctx)
	if err != nil {
		if ctx.Err() == nil {
			logSyncErr(err, "could not read package kinds: %v", err)
		}
		return false
	}
	fetched.FetchedAt = time.Now()

	r.mu.Lock()
	changed := fetched.Version != r.cache.Version
	r.setLocked(*fetched)
	path := r.cachePath
	r.mu.Unlock()
	if path != "" {
		if data, err := json.MarshalIndent(fetched, "", "  "); err == nil {
			_ = os.WriteFile(path, data, 0o600)
		}
	}
	return changed
}

func (r *packageKinds) fetch(ctx context.Context) (*packageKindsCache, error) {
	if r.sc == nil {
		return nil, fmt.Errorf("no storage client")
	}
	ctx, cancel := context.WithTimeout(ctx, packageKindsFetchTimeout)
	defer cancel()
	resp, err := r.sc.request(ctx, "GET", "/package-kinds", nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		// A Brick from before packages: no kinds to list.
		return &packageKindsCache{}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, r.sc.errFrom(resp)
	}
	var c packageKindsCache
	if err := json.NewDecoder(resp.Body).Decode(&c); err != nil {
		return nil, err
	}
	return &c, nil
}

// pointerExts lists every extension a pointer of kind may carry and still
// have it stripped from its file name to give the title: the kind's own and
// the fallback.
func (r *packageKinds) pointerExts(kind string) []string {
	ext := r.ext(kind)
	if ext == fallbackPointerExt {
		return []string{fallbackPointerExt}
	}
	return []string{ext, fallbackPointerExt}
}

// titleFromPointerName is the title a pointer file's name gives its package:
// the name with a trailing pointer extension (the kind's own, or the
// fallback) removed, compared case-insensitively.
func (r *packageKinds) titleFromPointerName(name, kind string) string {
	lower := strings.ToLower(name)
	for _, ext := range r.pointerExts(kind) {
		if strings.HasSuffix(lower, strings.ToLower(ext)) && len(name) > len(ext) {
			return name[:len(name)-len(ext)]
		}
	}
	return name
}
