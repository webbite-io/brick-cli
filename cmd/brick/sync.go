package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/charmbracelet/bubbles/key"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/huh"
	"github.com/charmbracelet/x/term"
	"github.com/fsnotify/fsnotify"
)

// tmpSuffix marks in-progress download files so the local tree walk and the
// watcher ignore them (see isIgnoredName).
const tmpSuffix = ".brick-tmp"

// --- Storage API types (subset of the OpenAPI schema) ---

type storageNode struct {
	ID        string    `json:"id"`
	ParentID  string    `json:"parentId"`
	Name      string    `json:"name"`
	NodeType  string    `json:"nodeType"` // file, folder, root
	SizeBytes int64     `json:"sizeBytes"`
	Etag      string    `json:"etag"`
	Path      string    `json:"path"`
	IsDeleted bool      `json:"isDeleted"`
	UpdatedAt time.Time `json:"updatedAt"`
	// ContentMD5 is the whole-file MD5 the server already has on record for
	// this node (see brick-api's model.Node.ContentMD5), returned as part of
	// the ordinary node listing — empty when unknown (a file uploaded before
	// content-MD5 support existed, or whose resumable chunks arrived out of
	// order). Comparing it against a local file's own MD5 (hashFileMD5) is
	// how verifyUnsyncedFileMatches confirms two files are identical without
	// any extra request: the node fetched from GET /children already carries
	// its own hash, so there's nothing left to ask the server.
	ContentMD5 string `json:"contentMd5,omitempty"`
	// PackageKind is set on a package: a folder an app owns as one document
	// ("writer.doc" is a Webbite Write document). Sync shows one as a pointer
	// file and never walks into it (see sync_packages.go). AppURL opens it in
	// its app. PackageID is set on a node inside a package, at any depth.
	PackageKind string `json:"packageKind,omitempty"`
	AppURL      string `json:"appUrl,omitempty"`
	PackageID   string `json:"packageId,omitempty"`

	// Set only on the sync engine's virtual pointer entries in its remote
	// tree (see packageEntry): the package's own title and folder path, and
	// the pointer file's canonical content.
	pkgTitle     string
	pkgFolderRel string
	pointer      string
}

// isPackage reports whether n is a package (of any kind). Client code
// compares packageKind only to empty: everything that differs between kinds
// comes from the package-kind registry.
func (n *storageNode) isPackage() bool { return n.PackageKind != "" }

type storageNodeList struct {
	Data  []storageNode `json:"data"`
	Count int64         `json:"count"`
}

type storageUploadResult struct {
	Node storageNode `json:"node"`
}

// storageQuota is the account's storage usage as reported by
// GET /v1/accounts/{accountId}/quota. UsedBytes covers the whole account
// (every user in it); CallingUser breaks out the share owned by the user this
// device is logged in as.
type storageQuota struct {
	QuotaBytes     int64            `json:"quotaBytes"`
	UsedBytes      int64            `json:"usedBytes"`
	RemainingBytes int64            `json:"remainingBytes"`
	CallingUser    storageQuotaUser `json:"callingUser"`
}

type storageQuotaUser struct {
	UsedBytes      int64 `json:"usedBytes"`
	UsedVideoBytes int64 `json:"usedVideoBytes"`
	UsedImageBytes int64 `json:"usedImageBytes"`
	UsedOtherBytes int64 `json:"usedOtherBytes"`
}

// --- Storage API client ---

// storageClient talks to the Storage API. Requests go to baseURL; token refresh
// goes to apiURL (the companion auth API). accountId is the tenant.
type storageClient struct {
	baseURL   string
	apiURL    string
	accountID string
	cfg       *Config
}

// request performs an authenticated request against /v1/accounts/{accountId}{path},
// transparently refreshing the access token once on a 401. It aborts early —
// without even dialing out, if ctx is already done — and any in-flight
// request is cancelled the moment ctx is done, rather than running to
// completion (or the 10-minute client timeout) regardless of cancellation.
func (sc *storageClient) request(ctx context.Context, method, path string, body []byte, headers map[string]string) (*http.Response, error) {
	full := "/v1/accounts/" + sc.accountID + path
	return authedRequest(ctx, sc.baseURL, sc.apiURL, method, full, body, headers, sc.cfg)
}

func (sc *storageClient) errFrom(resp *http.Response) error {
	body, _ := io.ReadAll(resp.Body)
	return &storageStatusError{code: resp.StatusCode, status: resp.Status, body: strings.TrimSpace(string(body))}
}

func (sc *storageClient) resolveRoot(ctx context.Context) (*storageNode, error) {
	resp, err := sc.request(ctx, "GET", "/resolve", nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, sc.errFrom(resp)
	}
	var node storageNode
	if err := json.NewDecoder(resp.Body).Decode(&node); err != nil {
		return nil, err
	}
	return &node, nil
}

// quota fetches the account's storage usage. Cheap enough (a single request
// returning counters the server already tracks) to call on startup and after
// every remote change that lands.
func (sc *storageClient) quota(ctx context.Context) (*storageQuota, error) {
	resp, err := sc.request(ctx, "GET", "/quota", nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, sc.errFrom(resp)
	}
	var q storageQuota
	if err := json.NewDecoder(resp.Body).Decode(&q); err != nil {
		return nil, err
	}
	return &q, nil
}

func (sc *storageClient) listChildren(ctx context.Context, parentID string) ([]storageNode, error) {
	var all []storageNode
	const limit = 200
	offset := 0
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// showHidden=true: without it the API follows the user's showHiddenFiles
		// setting, and a sync must see dot-files and dot-folders regardless.
		// skipPackageContents=true: a package is one item to this client, so
		// listing one (or a folder inside one) comes back empty rather than
		// with the assets its app keeps there.
		path := fmt.Sprintf("/nodes/%s/children?limit=%d&offset=%d&showHidden=true&skipPackageContents=true", url.PathEscape(parentID), limit, offset)
		resp, err := sc.request(ctx, "GET", path, nil, nil)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			err := sc.errFrom(resp)
			resp.Body.Close()
			return nil, err
		}
		var list storageNodeList
		decErr := json.NewDecoder(resp.Body).Decode(&list)
		resp.Body.Close()
		if decErr != nil {
			return nil, decErr
		}
		all = append(all, list.Data...)
		if len(list.Data) < limit {
			break
		}
		offset += limit
	}
	return all, nil
}

// checkUpdatesPageLimit is the page size for the incremental-sync feed. Large
// enough that the common no-change poll is a single request, while any page
// that does carry a change short-circuits the walk immediately.
const checkUpdatesPageLimit = 500

// checkUpdates reports whether anything the caller can see changed at or after
// `since`, and returns the server clock to adopt as the next `since`. It is the
// one-request replacement for walking every folder's children just to notice
// there was nothing to do.
//
// It stops at the first change found — the sync loop only needs to know
// *whether* to run a full reconcile, not the specifics — so a quiet account
// costs exactly one request. It must, however, follow nextCursor while a page
// comes back empty: an empty page with a non-empty cursor means the only
// changes on it were ones this user can't see (filtered out server-side), and a
// change they *can* see may still sit on a later page. The returned serverTime
// is always the first page's, the earliest snapshot, so adopting it as the
// cursor can never skip a change that lands during pagination.
func (sc *storageClient) checkUpdates(ctx context.Context, since int64) (changed bool, serverTime int64, err error) {
	cursor := ""
	haveServerTime := false
	for {
		if err := ctx.Err(); err != nil {
			return false, 0, err
		}
		path := fmt.Sprintf("/check-updates?since=%d&limit=%d", since, checkUpdatesPageLimit)
		if cursor != "" {
			path += "&cursor=" + cursor
		}
		resp, reqErr := sc.request(ctx, "GET", path, nil, nil)
		if reqErr != nil {
			return false, 0, reqErr
		}
		if resp.StatusCode != http.StatusOK {
			e := sc.errFrom(resp)
			resp.Body.Close()
			return false, 0, e
		}
		var out struct {
			Data       []storageNode `json:"data"`
			ServerTime int64         `json:"serverTime"`
			NextCursor string        `json:"nextCursor"`
		}
		decErr := json.NewDecoder(resp.Body).Decode(&out)
		resp.Body.Close()
		if decErr != nil {
			return false, 0, decErr
		}
		if !haveServerTime {
			serverTime = out.ServerTime
			haveServerTime = true
		}
		if len(out.Data) > 0 {
			return true, serverTime, nil
		}
		if out.NextCursor == "" {
			return false, serverTime, nil
		}
		cursor = out.NextCursor
	}
}

// checkUpdatesDeltaMaxPages bounds how many /check-updates pages
// checkUpdatesDelta will collect before giving up on patching the cached
// remote tree in place and telling its caller to fall back to a real walk
// instead. A handful of pages (a few thousand rows) safely covers the
// ordinary "someone edited a few files" case incremental patching exists
// for; a backlog bigger than that (e.g. after being offline a long time, or
// a bulk operation on the account) is cheaper and far less risky to resolve
// with one real recursive walk than by carefully replaying thousands of
// individual moves/renames onto an in-memory tree.
const checkUpdatesDeltaMaxPages = 4

// checkUpdatesDelta is checkUpdates' payload-carrying sibling: instead of
// stopping at the first sign of a change, it collects every changed node
// from `since` onward (following nextCursor across empty, filtered-out pages
// exactly as checkUpdates does) so the caller can patch its own cached tree
// directly instead of re-walking every folder with GET .../children just to
// rediscover the same handful of nodes it was already told about.
//
// tooManyPages is true when the feed didn't finish within
// checkUpdatesDeltaMaxPages pages; nodes is nil in that case and the caller
// should fall back to a real walk rather than trust a partial delta.
// serverTime is always the first page's, the same "earliest snapshot"
// invariant checkUpdates documents, so adopting it as the next `since` can
// never skip a change that landed mid-pagination.
func (sc *storageClient) checkUpdatesDelta(ctx context.Context, since int64) (nodes []storageNode, serverTime int64, tooManyPages bool, err error) {
	cursor := ""
	haveServerTime := false
	pages := 0
	for {
		if err := ctx.Err(); err != nil {
			return nil, 0, false, err
		}
		path := fmt.Sprintf("/check-updates?since=%d&limit=%d", since, checkUpdatesPageLimit)
		if cursor != "" {
			path += "&cursor=" + cursor
		}
		resp, reqErr := sc.request(ctx, "GET", path, nil, nil)
		if reqErr != nil {
			return nil, 0, false, reqErr
		}
		if resp.StatusCode != http.StatusOK {
			e := sc.errFrom(resp)
			resp.Body.Close()
			return nil, 0, false, e
		}
		var out struct {
			Data       []storageNode `json:"data"`
			ServerTime int64         `json:"serverTime"`
			NextCursor string        `json:"nextCursor"`
		}
		decErr := json.NewDecoder(resp.Body).Decode(&out)
		resp.Body.Close()
		if decErr != nil {
			return nil, 0, false, decErr
		}
		if !haveServerTime {
			serverTime = out.ServerTime
			haveServerTime = true
		}
		nodes = append(nodes, out.Data...)
		pages++
		if out.NextCursor == "" {
			return nodes, serverTime, false, nil
		}
		if pages >= checkUpdatesDeltaMaxPages {
			return nil, serverTime, true, nil
		}
		cursor = out.NextCursor
	}
}

// serverNow returns the server's current clock (unix seconds) via a
// /check-updates probe with a far-future `since`, so it comes back with an
// empty change set in a single request. Used to seed the incremental cursor
// (at startup, and after the periodic backstop reconcile) without walking the
// tree.
func (sc *storageClient) serverNow(ctx context.Context) (int64, error) {
	_, serverTime, err := sc.checkUpdates(ctx, int64(1)<<62)
	return serverTime, err
}

// delete soft-deletes a node (file or folder), moving it to trash. A 404 means
// it's already gone remotely, which is treated as success.
func (sc *storageClient) delete(ctx context.Context, nodeID string) error {
	resp, err := sc.request(ctx, "DELETE", "/nodes/"+url.PathEscape(nodeID), nil, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusNotFound {
		return sc.errFrom(resp)
	}
	return nil
}

func (sc *storageClient) createFolder(ctx context.Context, parentID, name string) (*storageNode, error) {
	body, _ := json.Marshal(map[string]string{"parentId": parentID, "name": name})
	resp, err := sc.request(ctx, "POST", "/nodes", body, map[string]string{"Content-Type": "application/json"})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusConflict {
		// Folder already exists remotely — find and reuse it.
		children, err := sc.listChildren(ctx, parentID)
		if err != nil {
			return nil, err
		}
		for _, ch := range children {
			if ch.Name == name && ch.NodeType == "folder" && !ch.IsDeleted && !ch.isPackage() {
				n := ch
				return &n, nil
			}
		}
		return nil, fmt.Errorf("folder %q reported as conflict but not found", name)
	}
	if resp.StatusCode != http.StatusCreated {
		return nil, sc.errFrom(resp)
	}
	var node storageNode
	if err := json.NewDecoder(resp.Body).Decode(&node); err != nil {
		return nil, err
	}
	return &node, nil
}

// folderSummary walks the entire remote tree under rootID and returns its
// direct folder children (for the onboarding "pick which folders to sync"
// prompt) along with the total size in bytes of every file in the tree.
func (sc *storageClient) folderSummary(ctx context.Context, rootID string) (topFolders []storageNode, totalSize int64, err error) {
	queue := []string{rootID}
	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		id := queue[0]
		queue = queue[1:]
		children, err := sc.listChildren(ctx, id)
		if err != nil {
			return nil, 0, err
		}
		for _, ch := range children {
			if ch.IsDeleted || ch.isPackage() {
				continue // a package is a document, never a folder to pick or walk
			}
			switch ch.NodeType {
			case "folder":
				if id == rootID {
					topFolders = append(topFolders, ch)
				}
				queue = append(queue, ch.ID)
			case "file":
				totalSize += ch.SizeBytes
			}
		}
	}
	return topFolders, totalSize, nil
}

// tokenMu serializes token refreshes across the goroutines that share a single
// *Config. The sync engine's HTTP requests all refresh reactively on a
// 401/403. The auth server issues single-use refresh tokens with no grace
// period, so two goroutines spending the same refresh token concurrently
// leaves the loser rejected and can revoke the whole token chain, surfacing
// as repeated 401s until the process restarts.
var tokenMu sync.Mutex

// currentAccessToken returns cfg.AccessToken under the token lock. Callers
// snapshot the token they present this way and pass it back to
// rotateAccessToken, so a refresh races against a stable value rather than a
// field another goroutine may be rewriting.
func currentAccessToken(cfg *Config) string {
	tokenMu.Lock()
	defer tokenMu.Unlock()
	return cfg.AccessToken
}

// rotateAccessToken refreshes cfg's tokens and returns the access token to
// retry with. presentedAccessToken is the token whose request was just
// rejected; if cfg.AccessToken no longer matches it, another goroutine already
// refreshed while we waited for the lock, so we adopt that result instead of
// replaying the now-revoked refresh token. The whole operation is serialized
// by tokenMu. A missing or rejected refresh token gives an error wrapping
// errGrantRejected (see refreshFailed); any other failure leaves the tokens
// as they were for the next attempt.
func rotateAccessToken(refreshAPIURL string, cfg *Config, presentedAccessToken string) (string, error) {
	tokenMu.Lock()
	defer tokenMu.Unlock()

	// A concurrent goroutine already rotated the token we presented; adopt it.
	if cfg.AccessToken != "" && cfg.AccessToken != presentedAccessToken {
		return cfg.AccessToken, nil
	}
	if cfg.RefreshToken == "" {
		return "", fmt.Errorf("%w: no refresh token available", errGrantRejected)
	}

	clientID := getEnv("OAUTH_CLIENT_ID", DefaultOAuthClientID)
	newAccess, newRefresh, newID, err := refreshAccessToken(refreshAPIURL, cfg.RefreshToken, clientID)
	if err != nil {
		return "", err
	}
	if newAccess != "" {
		cfg.AccessToken = newAccess
	}
	if newRefresh != "" {
		cfg.RefreshToken = newRefresh
	}
	if newID != "" {
		cfg.IDToken = newID
	}
	if err := saveConfig(cfg); err != nil {
		return "", err
	}
	return cfg.AccessToken, nil
}

// authedRequest performs an authenticated request with a binary body and custom
// headers, refreshing tokens once on a 401. reqBaseURL is the target service;
// refreshAPIURL is the companion auth API used for token refresh.
//
// The Storage API resolves the caller via the companion API's storage-authz
// endpoint, which recognizes first-party session JWTs and delegated OAuth2
// access tokens (introspected for their brick/brick:manage scopes) — not the
// OIDC ID token, which that endpoint rejects. So this helper sends
// cfg.AccessToken as the bearer, same as the rest of the CLI.
func authedRequest(ctx context.Context, reqBaseURL, refreshAPIURL, method, path string, body []byte, headers map[string]string, cfg *Config) (*http.Response, error) {
	client := &http.Client{Timeout: 10 * time.Minute}
	doRequest := func(token string) (*http.Response, error) {
		var r io.Reader
		if body != nil {
			r = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(reqBaseURL, "/")+path, r)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		return client.Do(req)
	}

	presented := currentAccessToken(cfg)
	resp, err := doRequest(presented)
	if err != nil {
		// Transport-level errors (connection reset, EOF) are common on a
		// pooled keep-alive connection that the server or an intermediate
		// proxy closed while idle — the pool doesn't know it's dead until a
		// request tries to use it. That's distinct from an HTTP-level auth
		// failure below, so it doesn't need a token refresh, just a retry:
		// the broken connection is evicted from the pool automatically and
		// the retry opens a fresh one.
		resp, err = doRequest(presented)
		if err != nil {
			return nil, err
		}
	}
	// The Storage API may report an expired token as 403 (it proxies token
	// validation to the auth API and historically collapsed a 401 there into a
	// 403), so refresh-and-retry on both statuses rather than 401 alone.
	if (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) && cfg.RefreshToken != "" {
		resp.Body.Close()
		newAccess, refreshErr := rotateAccessToken(refreshAPIURL, cfg, presented)
		if refreshErr != nil {
			return nil, refreshFailed(refreshErr)
		}
		if newAccess == "" {
			return nil, fmt.Errorf("%w; no access token available (run 'brick login')", errSessionExpired)
		}
		return doRequest(newAccess)
	}
	return resp, nil
}

// --- Sync state index (reconciliation source of truth) ---

// SyncEntry records the last-synced state of a single file, keyed by its path
// relative to the sync folder. It is what breaks the download/upload echo loop:
// a freshly downloaded file hashes to LocalHash, and a freshly uploaded file
// carries RemoteEtag, so neither re-triggers the opposite direction.
type SyncEntry struct {
	RelPath    string    `json:"relPath"`
	NodeID     string    `json:"nodeId"`
	RemoteEtag string    `json:"remoteEtag"`
	LocalHash  string    `json:"localHash"`
	LocalSize  int64     `json:"localSize"`
	SyncedAt   time.Time `json:"syncedAt"`
	// PackageKind is set when the file is a package's pointer (NodeID is the
	// package's), so a vanished pointer can be matched to one that appeared
	// elsewhere — a move — rather than read as a delete.
	PackageKind string `json:"packageKind,omitempty"`
}

type SyncState struct {
	Folder  string               `json:"folder"`
	Entries map[string]SyncEntry `json:"entries"`
	// Folders is the set of folder paths (relative, slash-separated) that have
	// been synced with the server. It is to directories what Entries is to
	// files: it lets reconcile tell a brand-new local folder (push) apart from
	// one that was synced and later deleted on the server (remove locally).
	Folders map[string]bool `json:"folders"`
	// FolderIDs maps a synced folder's path to its server node ID. Kept as a
	// separate map (rather than changing Folders' value type) so old state
	// files still parse cleanly. Node IDs are stable across a server-side
	// move/rename, which is what lets reconcile recognize "this is the same
	// folder at a new path" and mirror it with a local rename instead of
	// deleting and redownloading everything underneath it.
	FolderIDs map[string]string `json:"folderIds"`
	// ServerTime is the server clock (unix seconds) as of the last successful
	// remote-change poll — the cursor handed to GET /check-updates so each poll
	// only asks what changed since the previous one, instead of walking every
	// folder's children. Zero on a fresh state file; the first poll after
	// startup seeds it. Persisted so a restart resumes incremental polling
	// rather than re-scanning the whole tree on every tick.
	ServerTime int64 `json:"serverTime"`
	// ExcludeDirs is the excludeDirs list the index was last reconciled
	// with, so a pass can tell which folders have been un-excluded since —
	// see reconcileExcludeDirsChange.
	ExcludeDirs []string `json:"excludeDirs,omitempty"`
}

// syncStatePath returns the state file for one account, keyed by its account
// ID (a UUID) rather than the sync folder, so each account keeps its own
// synced-state bookkeeping even if two accounts share the same local folder.
func syncStatePath(accountID string) (string, error) {
	dir, err := configDir()
	if err != nil {
		return "", err
	}
	name := fmt.Sprintf("sync-state-%s.json", accountID)
	return filepath.Join(dir, name), nil
}

func loadSyncState(accountID, folder string) *SyncState {
	st := &SyncState{Folder: folder, Entries: map[string]SyncEntry{}, Folders: map[string]bool{}, FolderIDs: map[string]string{}}
	path, err := syncStatePath(accountID)
	if err != nil {
		return st
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return st
	}
	var loaded SyncState
	if err := json.Unmarshal(data, &loaded); err != nil {
		return st
	}
	if loaded.Entries == nil {
		loaded.Entries = map[string]SyncEntry{}
	}
	if loaded.Folders == nil {
		loaded.Folders = map[string]bool{}
	}
	if loaded.FolderIDs == nil {
		loaded.FolderIDs = map[string]string{}
	}
	loaded.Folder = folder
	return &loaded
}

// --- Sync engine ---

type syncEngine struct {
	sc        *storageClient
	folder    string
	accountID string
	rootID    string

	// excludeDirs are the configured excludeDirs entries (slash-separated,
	// relative to folder); files under them are never uploaded or downloaded.
	// Guarded by e.mu; changed mid-session only via pendingExcludeDirs.
	excludeDirs []string
	// pendingExcludeDirs holds an excludeDirs change made while the engine
	// runs (PATCH /settings), adopted at the start of the next pass.
	// Handed over this way rather than by taking e.mu, which a pass holds for
	// as long as it runs.
	pendingExcludeDirs atomic.Pointer[[]string]

	// firstSync is true only for the very first reconcileAll call of this
	// process. conflictMode ("device", "brick" or "copy") says how to resolve a
	// file that already exists on both sides with no prior sync history —
	// which can only happen during that first pass, when the sync folder was
	// pre-populated before ever being synced. Once firstSync is cleared, the
	// ordinary last-writer-wins-on-remote logic in reconcileFile applies to any
	// future coincidental double-create.
	firstSync    bool
	conflictMode string

	mu    sync.Mutex // serializes reconcile + state access
	state *SyncState

	downloaded atomic.Int64
	uploaded   atomic.Int64
	deleted    atomic.Int64
	moved      atomic.Int64

	recentMu        sync.Mutex
	recentlyWritten map[string]time.Time

	// paused gates reconcileAll calls from the debounce worker and poll
	// ticker (sync.go's runStorageSync goroutines) without tearing down the
	// fsnotify watcher, so resuming is instant rather than needing a full
	// rescan. Toggled from the interactive TUI's pause shortcut.
	paused atomic.Bool

	// ctrlMu guards the live-status fields below, which are read from
	// goroutines other than the one reconciling. It is deliberately distinct
	// from mu (which serializes reconcile passes) so a status read never
	// blocks on an in-progress reconcile.
	ctrlMu        sync.RWMutex
	ctrlState     string // "starting" | "syncing" | "idle" | "error"
	ctrlLastError string
	ctrlLastSync  time.Time
	ctrlInFlight  *controlInFlight
	ctrlActivity  []controlActivityEvent

	// onQuota, when set, is called with each freshly fetched quota so the
	// interactive banner can repaint its storage line. Runs on whichever
	// goroutine did the refresh. Assigned once during setup, before any of
	// them start.
	onQuota func(*storageQuota)

	// quotaErrOnce keeps a persistently failing quota fetch — an older server
	// without the endpoint, say — from logging on every remote change. Quota
	// is decoration around syncing, so one report of the problem is enough.
	quotaErrOnce sync.Once

	// wrapFetchRemote and wrapCompareLocal, when set, wrap reconcileAll's
	// buildRemoteTree/buildLocalTree calls with a spinner — the same
	// "Fetching folder tree from Brick..." / "Comparing local files with
	// folder tree..." rows `sync --dry-run` shows, rendered either into the
	// interactive TUI's log pane or directly on stdout (see runWithSpinner
	// and runWithSpinnerTUI). runSyncLoop sets these only around the initial
	// bootstrap reconcileAll call and clears them immediately after, so later
	// debounce- or poll-triggered passes run silently as before — those are
	// normally fast enough that a spinner would just be noise. nil (the
	// default) for every pass, in which case the wrapped call runs directly.
	wrapFetchRemote  func(fn func() error) error
	wrapCompareLocal func(fn func() error) error

	// remoteTreeCache mirrors the last full remote tree walk reconcileAll's
	// fetchRemote step actually performed (buildRemoteTree's three maps),
	// tagged with the server clock as of that walk in remoteTreeAsOf (0 =
	// no cache yet). Reused on a later pass whenever a cheap /check-updates
	// probe against remoteTreeAsOf confirms nothing has changed remotely
	// since — sparing a full recursive GET .../children walk of every
	// folder on every reconcile, which would otherwise happen even for one
	// triggered purely by a local filesystem change.
	//
	// Safe to reuse across passes despite reconcileAll mutating these same
	// maps in place while it runs (ensureRemoteFolder adds folders it just
	// created; pruneRemoteSubtree removes a trashed folder's descendants):
	// Go maps are reference types, so the cache automatically picks up
	// those in-pass changes too. Any OTHER change — including ones this
	// same pass just made itself, like an upload or a delete, which
	// reconcileFile never reflects back into these maps directly — is still
	// caught: it necessarily post-dates remoteTreeAsOf, so the very next
	// pass's check-updates probe reports it and forces a fresh walk rather
	// than reusing a now-stale cache.
	//
	// Guarded by e.mu like everything else reconcileAll touches: only ever
	// read or written from inside a locked reconcileAllImpl call, never
	// from outside it.
	remoteTreeFiles    map[string]storageNode
	remoteTreeFolders  map[string]storageNode
	remoteTreeFolderID map[string]string
	remoteTreeAsOf     int64
	// remoteTreeIDToRel maps a remote node's ID to its current cached rel
	// path, across both remoteTreeFiles and remoteTreeFolders. It exists
	// solely so applyRemoteDelta can tell "this changed node is at a new
	// path" (a move/rename) apart from "this is the first time we've seen
	// it" without a linear scan of the tree, by finding the rel path a
	// node's ID was cached under before this delta arrived. Kept in sync
	// incrementally by applyRemoteDelta and rewriteRemotePrefix; rebuilt
	// from scratch alongside every full buildRemoteTree walk, and maintained
	// incrementally by everything that moves a cached node: applyRemoteDelta,
	// rewriteRemotePrefix, ensureRemoteFolder and pruneRemoteSubtree. An
	// uploaded *file* needs no entry here — recordUpload caches nothing for the
	// delta to contradict, so the first report of it is simply a new node — but
	// a folder this client created does, since it is in the cached tree already
	// and a move of it has to be told apart from a first sighting.
	remoteTreeIDToRel map[string]string

	// localTree{Files,Dirs} mirror the local sync folder the same way
	// remoteTree{Files,Folders} mirror the remote one: a persistent snapshot,
	// kept fresh either by a full buildLocalTree walk or by patching just the
	// paths the filesystem watcher reported changed (see applyLocalChanges),
	// so a single local edit doesn't require re-stat'ing every file in the
	// folder to notice it. localTreeValid is false until the first walk
	// populates them (also forced false is never needed after that: once
	// this engine's process is watching the folder, every local change flows
	// through markLocalChange/applyLocalChanges, so the cache never goes
	// stale on its own). Guarded by e.mu like remoteTreeCache.
	localTreeFiles map[string]int64
	localTreeDirs  map[string]bool
	localTreeValid bool

	// filesConverged is true once a reconcileAllImpl pass has run its file
	// pass (pass 3) to completion without being interrupted. See
	// reconcileAllImpl's wasConverged comment for why pass 3's
	// scoped-affected-rels shortcut requires this to have been true going
	// into the pass, not just remoteIncremental/localIncremental.
	filesConverged bool

	// pendingMu guards pendingLocal, the set of rel paths the filesystem
	// watcher has reported changed since the debounce worker last drained
	// it. Deliberately a separate lock from e.mu: watcher events arrive on
	// their own goroutine at any time, including while a reconcile pass
	// already holds e.mu, and must never block on one just to record which
	// path changed.
	pendingMu    sync.Mutex
	pendingLocal map[string]bool

	// kinds is the account's package-kind registry (see packagekinds.go):
	// which extension a package's pointer file gets, and what one is called.
	// nil knows no kinds, and every package gets the fallback extension.
	kinds *packageKinds
	// rejectedPointers maps the rel path of a local pointer file this client
	// won't act on (another account's package, or one that is gone) to its
	// node id, so the refusal is reported once rather than on every pass.
	// Guarded by e.mu.
	rejectedPointers map[string]string
	// dryRunPointerLabels is set only by `brick sync --dry-run`: what each
	// new local pointer would do (see planDryRunPointers).
	dryRunPointerLabels map[string]string
}

// controlInFlight describes the single file transfer in progress, if any.
type controlInFlight struct {
	RelPath   string `json:"relPath"`
	Direction string `json:"direction"` // "upload" | "download"
}

// controlActivityEvent is one entry in the bounded recent-activity feed the
// engine keeps for the interactive banner.
type controlActivityEvent struct {
	Kind    string    `json:"kind"` // "upload" | "download" | "update" | "trash" | "remove" | "keep-both"
	RelPath string    `json:"relPath"`
	At      time.Time `json:"at"`
}

// controlActivityCap bounds the in-memory activity ring buffer.
const controlActivityCap = 200

// setState updates the coarse sync state reported by statusSnapshot. It does
// not touch paused: statusSnapshot overlays "paused" on top of whatever state
// is recorded here for as long as e.paused is set.
func (e *syncEngine) setState(s string) {
	e.ctrlMu.Lock()
	e.ctrlState = s
	e.ctrlMu.Unlock()
}

// setSynced records a successful reconcile pass.
func (e *syncEngine) setSynced() {
	e.ctrlMu.Lock()
	e.ctrlState = "idle"
	e.ctrlLastError = ""
	e.ctrlLastSync = time.Now()
	e.ctrlMu.Unlock()
}

// setSyncError records a failed reconcile pass.
func (e *syncEngine) setSyncError(err error) {
	e.ctrlMu.Lock()
	e.ctrlState = "error"
	e.ctrlLastError = err.Error()
	e.ctrlMu.Unlock()
}

// setInFlight/clearInFlight track the single file transfer in progress, if
// any, for statusSnapshot's InFlight field.
func (e *syncEngine) setInFlight(relPath, direction string) {
	e.ctrlMu.Lock()
	e.ctrlInFlight = &controlInFlight{RelPath: relPath, Direction: direction}
	e.ctrlMu.Unlock()
}

func (e *syncEngine) clearInFlight() {
	e.ctrlMu.Lock()
	e.ctrlInFlight = nil
	e.ctrlMu.Unlock()
}

// publishActivity appends to the bounded recent-activity feed, dropping the
// oldest entry once controlActivityCap is reached.
func (e *syncEngine) publishActivity(kind, relPath string) {
	e.ctrlMu.Lock()
	defer e.ctrlMu.Unlock()
	e.ctrlActivity = append(e.ctrlActivity, controlActivityEvent{Kind: kind, RelPath: relPath, At: time.Now()})
	if len(e.ctrlActivity) > controlActivityCap {
		e.ctrlActivity = e.ctrlActivity[len(e.ctrlActivity)-controlActivityCap:]
	}
}

// recentActivity returns up to limit of the most recent activity events,
// newest first.
func (e *syncEngine) recentActivity(limit int) []controlActivityEvent {
	e.ctrlMu.RLock()
	defer e.ctrlMu.RUnlock()
	n := len(e.ctrlActivity)
	if limit > n {
		limit = n
	}
	out := make([]controlActivityEvent, limit)
	for i := 0; i < limit; i++ {
		out[i] = e.ctrlActivity[n-1-i]
	}
	return out
}

// setPaused toggles whether the debounce worker in runStorageSync is allowed
// to call reconcileAll. Logs the transition, but only when it actually
// changes state, so a redundant pause/resume call (e.g. two
// clients pausing at once) doesn't print twice.
func (e *syncEngine) setPaused(p bool) {
	if !e.paused.CompareAndSwap(!p, p) {
		return
	}
	if p {
		log.Printf(syncLogPrefix + "⏸ Paused")
	} else {
		log.Printf(syncLogPrefix + "▶ Resumed")
	}
}

// errPausedMidPass signals that e.paused flipped true while reconcileAll was
// partway through a pass, so it unwound early instead of running to
// completion or blocking until resumed. It is not a real failure — setPaused
// already logged the pause — so every place this can surface (reconcileAll's
// own state bookkeeping, and each of its callers below) treats it the same
// way it already treats ctx cancellation: silently, without recording a sync
// error or printing a second log line under "Sync: ⏸ Paused".
var errPausedMidPass = errors.New("sync paused mid-pass")

// checkInterrupted reports whether reconcileAll should stop iterating and
// return: either ctx was cancelled, or e.paused became true since the pass
// started. Callers check this only between whole files/folders, never inside
// a single transfer, so pausing can never leave a partial upload/download —
// the same guarantee ctx cancellation already relies on (see downloadFile's
// atomicWrite and the in-memory upload/download bodies).
func (e *syncEngine) checkInterrupted(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if e.paused.Load() {
		return errPausedMidPass
	}
	return nil
}

// controlStatus is the engine's live-status snapshot.
type controlStatus struct {
	State               string           `json:"state"`
	Folder              string           `json:"folder"`
	LastError           string           `json:"lastError,omitempty"`
	LastSyncCompletedAt time.Time        `json:"lastSyncCompletedAt,omitempty"`
	Counters            controlCounters  `json:"counters"`
	InFlight            *controlInFlight `json:"inFlight"`
}

type controlCounters struct {
	Uploaded   int64 `json:"uploaded"`
	Downloaded int64 `json:"downloaded"`
	Deleted    int64 `json:"deleted"`
	Moved      int64 `json:"moved"`
}

// statusSnapshot builds the current status payload. paused overlays the
// underlying reconcile-derived state, matching setState's contract above.
func (e *syncEngine) statusSnapshot() controlStatus {
	e.ctrlMu.RLock()
	defer e.ctrlMu.RUnlock()
	state := e.ctrlState
	if e.paused.Load() {
		state = "paused"
	}
	return controlStatus{
		State:               state,
		Folder:              e.folder,
		LastError:           e.ctrlLastError,
		LastSyncCompletedAt: e.ctrlLastSync,
		Counters: controlCounters{
			Uploaded:   e.uploaded.Load(),
			Downloaded: e.downloaded.Load(),
			Deleted:    e.deleted.Load(),
			Moved:      e.moved.Load(),
		},
		InFlight: e.ctrlInFlight,
	}
}

// refreshQuota fetches the account's storage usage for the interactive
// banner, delivering it through onQuota.
func (e *syncEngine) refreshQuota(ctx context.Context) (*storageQuota, error) {
	if e.sc == nil {
		return nil, errors.New("no storage client")
	}
	q, err := e.sc.quota(ctx)
	if err != nil {
		return nil, err
	}
	e.ctrlMu.RLock()
	onQuota := e.onQuota
	e.ctrlMu.RUnlock()
	if onQuota != nil {
		onQuota(q)
	}
	return q, nil
}

// refreshQuotaAsync refreshes the cached quota off the caller's goroutine, so
// a slow or unreachable quota endpoint never holds up a sync pass. Failures
// are reported once and then stay quiet (see quotaErrOnce).
func (e *syncEngine) refreshQuotaAsync(ctx context.Context) {
	go func() {
		if _, err := e.refreshQuota(ctx); err != nil && ctx.Err() == nil {
			e.quotaErrOnce.Do(func() { logSyncErr(err, "could not read storage quota: %v", err) })
		}
	}()
}

func (e *syncEngine) markRecentlyWritten(abs string) {
	e.recentMu.Lock()
	e.recentlyWritten[abs] = time.Now()
	e.recentMu.Unlock()
}

// isOwnEcho reports whether a watcher event is most likely the echo of a
// file the engine itself just wrote (downloadFile, writePointer), which must
// not be read back as a local edit. The engine's writes only ever create or
// replace a file, so a remove or rename of a path that is now gone is the
// user's, even within the recent-write window: dropping it would hide the
// old name in a rename, and the new name alone would read as a copy (for a
// package pointer, a second package, with the original trashed by the next
// full pass). Costs one Lstat, and only for such events on a recently
// written path; a replace-in-place echo (kqueue and Windows report the
// replaced target as removed) still finds the file and stays suppressed.
func (e *syncEngine) isOwnEcho(ev fsnotify.Event) bool {
	if !e.isRecentlyWritten(ev.Name) {
		return false
	}
	if ev.Has(fsnotify.Remove) || ev.Has(fsnotify.Rename) {
		if _, err := os.Lstat(ev.Name); errors.Is(err, fs.ErrNotExist) {
			return false
		}
	}
	return true
}

func (e *syncEngine) isRecentlyWritten(abs string) bool {
	e.recentMu.Lock()
	defer e.recentMu.Unlock()
	t, ok := e.recentlyWritten[abs]
	if !ok {
		return false
	}
	if time.Since(t) > 3*time.Second {
		delete(e.recentlyWritten, abs)
		return false
	}
	return true
}

// markLocalChange records that the filesystem watcher saw activity at rel
// (relative to e.folder, slash-separated) since the debounce worker last drained
// the set. Safe to call from the watcher's own goroutine while a reconcile pass
// is in progress.
func (e *syncEngine) markLocalChange(rel string) {
	if rel == "" || rel == "." {
		return
	}
	e.pendingMu.Lock()
	if e.pendingLocal == nil {
		e.pendingLocal = map[string]bool{}
	}
	e.pendingLocal[rel] = true
	e.pendingMu.Unlock()
}

// drainLocalChanges returns every rel path marked by markLocalChange since the
// last drain and clears the set, so the debounce worker can reconcile exactly
// what changed rather than treat every trigger as "something, somewhere,
// changed". Returns nil (not just empty) when nothing was pending, which
// callers use to distinguish "no known local changes" from "some local
// changes".
func (e *syncEngine) drainLocalChanges() []string {
	e.pendingMu.Lock()
	defer e.pendingMu.Unlock()
	if len(e.pendingLocal) == 0 {
		return nil
	}
	paths := make([]string, 0, len(e.pendingLocal))
	for p := range e.pendingLocal {
		paths = append(paths, p)
	}
	e.pendingLocal = nil
	return paths
}

// applyLocalChanges patches localTreeFiles/localTreeDirs for exactly the rel
// paths the filesystem watcher reported, instead of a full filepath.WalkDir of
// the whole sync folder — the local counterpart of applyRemoteDelta. Returns
// the file rels reconcileAllImpl's file pass needs to check this round: each
// changed path itself (if it's a file), plus — for a directory that just
// appeared — every file discovered by a walk scoped to that new subtree alone
// (fsnotify fires one Create event for a directory moved or copied in from
// elsewhere, never one per file already inside it), plus — for a directory
// that's now gone — every file this engine last knew to live under it, read
// from the sync index and the outgoing cache rather than the disk, since the
// disk copy no longer exists to walk.
//
// Callers must hold e.mu (localTreeFiles/localTreeDirs follow the same rule as
// remoteTreeCache).
func (e *syncEngine) applyLocalChanges(changedPaths []string) []string {
	seen := map[string]bool{}
	var affected []string
	add := func(rel string) {
		if !seen[rel] {
			seen[rel] = true
			affected = append(affected, rel)
		}
	}

	for _, rel := range changedPaths {
		if rel == "" || rel == "." || isIgnoredPath(rel) {
			continue
		}
		abs := filepath.Join(e.folder, filepath.FromSlash(rel))
		info, err := os.Lstat(abs)
		if err != nil {
			if e.localTreeDirs[rel] {
				// A whole directory vanished (removed, or renamed away) —
				// expand to every file we knew lived under it, since there's
				// no disk copy left to walk.
				prefix := rel + "/"
				delete(e.localTreeDirs, rel)
				for k := range e.localTreeDirs {
					if strings.HasPrefix(k, prefix) {
						delete(e.localTreeDirs, k)
					}
				}
				for k := range e.localTreeFiles {
					if k == rel || strings.HasPrefix(k, prefix) {
						delete(e.localTreeFiles, k)
						add(k)
					}
				}
				// The index may know about descendants the local-tree cache
				// doesn't (e.g. a file that was only ever synced, never
				// itself part of an incremental patch) — sweep it too so a
				// stale entry doesn't survive the removal unnoticed.
				for k := range e.state.Entries {
					if k == rel || strings.HasPrefix(k, prefix) {
						add(k)
					}
				}
			} else {
				delete(e.localTreeFiles, rel)
				add(rel)
			}
			continue
		}
		if info.IsDir() {
			// A file at this exact rel a moment ago, replaced by a directory
			// of the same name -> drop the stale file entry so a later
			// lookup at rel doesn't see both.
			delete(e.localTreeFiles, rel)
			e.localTreeDirs[rel] = true
			_ = filepath.WalkDir(abs, func(p string, d fs.DirEntry, walkErr error) error {
				if walkErr != nil {
					return walkErr
				}
				if p == abs {
					return nil
				}
				if isIgnoredName(d.Name()) {
					if d.IsDir() {
						return filepath.SkipDir
					}
					return nil
				}
				childRel := filepath.ToSlash(mustRel(e.folder, p))
				if d.IsDir() {
					e.localTreeDirs[childRel] = true
					return nil
				}
				childInfo, infoErr := d.Info()
				if infoErr != nil {
					return infoErr
				}
				e.localTreeFiles[childRel] = childInfo.Size()
				add(childRel)
				return nil
			})
			continue
		}
		// Symmetric to the directory case above: a directory at this rel a
		// moment ago, replaced by a file of the same name.
		delete(e.localTreeDirs, rel)
		e.localTreeFiles[rel] = info.Size()
		add(rel)
	}
	return affected
}

// buildRemoteTree walks the remote node tree and returns files and folders keyed
// by slash-separated path relative to the root, plus a folderID lookup ("" = root).
func (e *syncEngine) buildRemoteTree(ctx context.Context) (files, folders map[string]storageNode, folderID map[string]string, err error) {
	files = map[string]storageNode{}
	folders = map[string]storageNode{}
	folderID = map[string]string{"": e.rootID}

	type item struct{ id, rel string }
	// Packages are named only once the walk is done (see namePackages): the
	// registry may need fetching first for a kind it doesn't list yet, and a
	// pointer's name must not take one a real file or folder has.
	var packages []walkedPackage
	queue := []item{{e.rootID, ""}}
	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, err
		}
		cur := queue[0]
		queue = queue[1:]
		children, listErr := e.sc.listChildren(ctx, cur.id)
		if listErr != nil {
			return nil, nil, nil, listErr
		}
		for _, ch := range children {
			if ch.IsDeleted || isIgnoredName(ch.Name) {
				continue
			}
			rel := ch.Name
			if cur.rel != "" {
				rel = cur.rel + "/" + ch.Name
			}
			if ch.isPackage() {
				// One item, never walked into: its contents belong to its app.
				packages = append(packages, walkedPackage{parentRel: cur.rel, node: ch})
				continue
			}
			switch ch.NodeType {
			case "folder":
				folders[rel] = ch
				folderID[rel] = ch.ID
				queue = append(queue, item{ch.ID, rel})
			case "file":
				files[rel] = ch
			}
		}
	}
	e.namePackages(ctx, packages, files, folders)
	return files, folders, folderID, nil
}

// buildRemoteIDIndex returns the ID -> rel path index applyRemoteDelta needs,
// covering both files and folders. Rebuilt from scratch alongside every full
// buildRemoteTree walk (see fetchRemote in reconcileAllImpl).
func buildRemoteIDIndex(files, folders map[string]storageNode) map[string]string {
	idx := make(map[string]string, len(files)+len(folders))
	for rel, n := range files {
		idx[n.ID] = rel
	}
	for rel, n := range folders {
		idx[n.ID] = rel
	}
	return idx
}

// applyRemoteDelta patches remoteTreeFiles/remoteTreeFolders/remoteTreeFolderID
// (and remoteTreeIDToRel) in place from a batch of changed nodes returned by
// /check-updates, in place of a full recursive GET .../children walk of every
// folder — the point of checkUpdatesDelta existing at all. nodes is expected to
// be one checkUpdatesDelta call's worth (bounded by checkUpdatesDeltaMaxPages);
// a backlog too big to fit that is handled by falling back to a real walk
// instead of calling this, not by calling this repeatedly.
//
// A node with IsDeleted true is a trash (soft delete, or a purge of something
// already trashed). brick-api's SoftDeleteNode bumps updated_at on every
// descendant of a trashed folder too, not just the folder itself, so each one
// is reported here individually — no manual subtree cascade is needed the way
// pruneRemoteSubtree needs one when trashing a folder from this client.
//
// A node whose path changed without being deleted is either genuinely new
// (no prior cached rel) or a move/rename (a prior cached rel under a
// different path) — the latter needs the folder case to also carry its
// already-cached descendants along, via rewriteRemotePrefix, since
// check-updates does not bump a descendant's own updated_at just because an
// ancestor moved: only the moved node's own row does.
//
// Returns the rel path of every file-type node the delta touched — the new
// path for a live file, the path it was removed from for a trashed one —
// which is exactly what reconcileAllImpl's file pass needs to know to react
// (folders need no such list: passes 0-2/4/5 already scan the full, now
// up-to-date, folder maps unconditionally).
func (e *syncEngine) applyRemoteDelta(nodes []storageNode) (affectedFiles []string) {
	if e.remoteTreeIDToRel == nil {
		e.remoteTreeIDToRel = map[string]string{}
	}
	for _, n := range nodes {
		rel := strings.Trim(n.Path, "/")
		oldRel, hadOld := e.remoteTreeIDToRel[n.ID]
		if !n.IsDeleted && isIgnoredPath(rel) {
			// Created in, or moved/renamed into, an ignored path: from here on
			// it doesn't exist as far as sync is concerned. A move reports only
			// the moved row, so drop a moved folder's cached descendants too.
			if hadOld {
				prefix := oldRel + "/"
				for k, f := range e.remoteTreeFiles {
					if k == oldRel || strings.HasPrefix(k, prefix) {
						delete(e.remoteTreeFiles, k)
						delete(e.remoteTreeIDToRel, f.ID)
						affectedFiles = append(affectedFiles, k)
					}
				}
				for k, f := range e.remoteTreeFolders {
					if k == oldRel || strings.HasPrefix(k, prefix) {
						delete(e.remoteTreeFolders, k)
						delete(e.remoteTreeFolderID, k)
						delete(e.remoteTreeIDToRel, f.ID)
					}
				}
			}
			continue
		}
		if n.IsDeleted {
			removedRel := rel
			if hadOld {
				removedRel = oldRel
				delete(e.remoteTreeFiles, oldRel)
				delete(e.remoteTreeFolders, oldRel)
				delete(e.remoteTreeFolderID, oldRel)
				delete(e.remoteTreeIDToRel, n.ID)
			} else if rel != "" {
				// Not previously cached under any rel (e.g. it arrived and
				// left within the same delta, or predates this process) —
				// still worth a defensive delete at its reported path in
				// case it's there under a stale assumption.
				delete(e.remoteTreeFiles, rel)
				delete(e.remoteTreeFolders, rel)
				delete(e.remoteTreeFolderID, rel)
			}
			if (n.NodeType == "file" || n.isPackage()) && removedRel != "" {
				affectedFiles = append(affectedFiles, removedRel)
			}
			continue
		}
		if rel == "" {
			continue // no readable path on a live node shouldn't happen; skip rather than mis-file it at the root
		}
		if n.isPackage() {
			// A package is cached as its pointer file, a virtual file entry;
			// a rename or move is then a file move, mirrored locally by
			// applyRemoteFileMoves.
			pkg, vrel := e.packageEntry(parentOf(rel), n, oldRel, func(vrel string) bool {
				if f, ok := e.remoteTreeFiles[vrel]; ok && f.ID != n.ID {
					return true
				}
				_, isFolder := e.remoteTreeFolders[vrel]
				return isFolder
			})
			if hadOld && oldRel != vrel {
				delete(e.remoteTreeFiles, oldRel)
				affectedFiles = append(affectedFiles, oldRel)
			}
			e.remoteTreeFiles[vrel] = pkg
			e.remoteTreeIDToRel[n.ID] = vrel
			affectedFiles = append(affectedFiles, vrel)
			continue
		}
		switch n.NodeType {
		case "folder":
			if hadOld && oldRel != rel {
				e.rewriteRemotePrefix(oldRel, rel)
				delete(e.remoteTreeFolders, oldRel)
				delete(e.remoteTreeFolderID, oldRel)
				if isExcludedPath(oldRel, e.excludeDirs) != isExcludedPath(rel, e.excludeDirs) {
					// Moved into or out of an excluded folder: pass 0 never
					// mirrors that locally (see applyRemoteFolderMoves), so
					// the file pass must visit every file under both paths —
					// to remove the local copies left at the old one, or to
					// download the ones that just became synced at the new.
					prefix := rel + "/"
					for k := range e.remoteTreeFiles {
						if strings.HasPrefix(k, prefix) {
							affectedFiles = append(affectedFiles, k, oldRel+"/"+strings.TrimPrefix(k, prefix))
						}
					}
				}
			}
			e.remoteTreeFolders[rel] = n
			e.remoteTreeFolderID[rel] = n.ID
			e.remoteTreeIDToRel[n.ID] = rel
		case "file":
			if hadOld && oldRel != rel {
				delete(e.remoteTreeFiles, oldRel)
				// The file itself may already have been mirrored to its new
				// local path by pass 0 (applyRemoteFileMoves), which also
				// migrates its index entry — but not always (no local copy to
				// move, or the destination was already occupied). Include the
				// old rel too so the file pass gets a chance to drop a stale
				// index entry left behind at it either way.
				affectedFiles = append(affectedFiles, oldRel)
			}
			e.remoteTreeFiles[rel] = n
			e.remoteTreeIDToRel[n.ID] = rel
			affectedFiles = append(affectedFiles, rel)
		}
	}
	return affectedFiles
}

// rewriteRemotePrefix mirrors a folder's move/rename onto every remote-tree
// entry cached under its old path (itself already handled by the caller),
// the remote-cache counterpart of rewritePrefix — needed because
// check-updates reports only the moved folder's own row, never its
// descendants', whose *computed* paths change just the same.
func (e *syncEngine) rewriteRemotePrefix(oldRel, newRel string) {
	oldPrefix, newPrefix := oldRel+"/", newRel+"/"
	rewrite := func(rel string) string {
		return newPrefix + strings.TrimPrefix(rel, oldPrefix)
	}
	for k, v := range e.remoteTreeFolders {
		if !strings.HasPrefix(k, oldPrefix) {
			continue
		}
		nk := rewrite(k)
		delete(e.remoteTreeFolders, k)
		e.remoteTreeFolders[nk] = v
		if id, ok := e.remoteTreeFolderID[k]; ok {
			delete(e.remoteTreeFolderID, k)
			e.remoteTreeFolderID[nk] = id
		}
		e.remoteTreeIDToRel[v.ID] = nk
	}
	for k, v := range e.remoteTreeFiles {
		if !strings.HasPrefix(k, oldPrefix) {
			continue
		}
		nk := rewrite(k)
		delete(e.remoteTreeFiles, k)
		e.remoteTreeFiles[nk] = v
		e.remoteTreeIDToRel[v.ID] = nk
	}
}

// buildLocalTree walks the sync folder and returns file paths (with sizes) and
// directory paths, keyed by slash-separated path relative to the folder.
func (e *syncEngine) buildLocalTree() (files map[string]int64, dirs map[string]bool, err error) {
	files = map[string]int64{}
	dirs = map[string]bool{}
	err = filepath.WalkDir(e.folder, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == e.folder {
			return nil
		}
		if isIgnoredName(d.Name()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel := filepath.ToSlash(mustRel(e.folder, path))
		if d.IsDir() {
			dirs[rel] = true
			return nil
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return infoErr
		}
		files[rel] = info.Size()
		return nil
	})
	return files, dirs, err
}

// applyRemoteFolderMoves detects folders that were renamed or moved on the
// server (same node ID, a different path) and mirrors that with a single
// local os.Rename, instead of letting the normal reconcile passes tear down
// the old path and redownload every file underneath the new one. Candidates
// are processed shallowest-first; after each rename, any not-yet-processed
// candidate nested under it has its oldRel adjusted to the location the
// rename just carried it to, so a folder and one of its subfolders both being
// renamed in the same poll cycle still resolves to two renames rather than
// losing the inner one.
func (e *syncEngine) applyRemoteFolderMoves(remoteFolders map[string]storageNode, localDirs map[string]bool, localFiles map[string]int64) {
	oldRelByID := map[string]string{}
	for rel, id := range e.state.FolderIDs {
		oldRelByID[id] = rel
	}

	type move struct{ oldRel, newRel string }
	var moves []move
	for newRel, node := range remoteFolders {
		if oldRel, ok := oldRelByID[node.ID]; ok && oldRel != newRel {
			moves = append(moves, move{oldRel, newRel})
		}
	}
	sort.Slice(moves, func(i, j int) bool {
		return strings.Count(moves[i].newRel, "/") < strings.Count(moves[j].newRel, "/")
	})

	for i := range moves {
		m := moves[i]
		if m.oldRel == m.newRel {
			continue // already carried into place by an ancestor's rename above
		}
		if isExcludedPath(m.oldRel, e.excludeDirs) || isExcludedPath(m.newRel, e.excludeDirs) {
			// Into an excluded folder: it's no longer synced, so let the
			// normal passes treat the old path as deleted on the server
			// rather than carry a local copy into a folder sync ignores. Out
			// of one: there's no synced local copy to carry; the normal
			// passes download it at the new path.
			continue
		}
		if !localDirs[m.oldRel] || localDirs[m.newRel] {
			// Nothing to move locally, or the destination is already occupied
			// by an unrelated local directory -> fall back to the normal
			// create/remove passes rather than risk clobbering content.
			continue
		}
		oldAbs := filepath.Join(e.folder, filepath.FromSlash(m.oldRel))
		newAbs := filepath.Join(e.folder, filepath.FromSlash(m.newRel))
		if err := os.MkdirAll(filepath.Dir(newAbs), 0o755); err != nil {
			log.Printf("move folder %s -> %s: %v", m.oldRel, m.newRel, err)
			continue
		}
		if err := os.Rename(oldAbs, newAbs); err != nil {
			log.Printf("move folder %s -> %s: %v", m.oldRel, m.newRel, err)
			continue
		}
		e.rewritePrefix(m.oldRel, m.newRel, localDirs, localFiles)
		oldPrefix := m.oldRel + "/"
		for j := i + 1; j < len(moves); j++ {
			if moves[j].oldRel == m.oldRel || strings.HasPrefix(moves[j].oldRel, oldPrefix) {
				moves[j].oldRel = m.newRel + moves[j].oldRel[len(m.oldRel):]
			}
		}
		e.moved.Add(1)
		log.Printf(syncLogPrefix+"→ Moved %s to %s", m.oldRel, m.newRel)
		e.publishActivity("move-folder", m.newRel)
	}
}

// applyRemoteFileMoves detects files that were moved or renamed on the server
// independently of their containing folder (same node ID, a different path)
// and mirrors that with a local os.Rename instead of a delete-and-download.
// Runs after applyRemoteFolderMoves, so files already relocated by a folder
// move show no discrepancy here (their index entry already matches the new
// path).
func (e *syncEngine) applyRemoteFileMoves(remoteFiles map[string]storageNode, localFiles map[string]int64) {
	oldRelByID := map[string]string{}
	for rel, entry := range e.state.Entries {
		oldRelByID[entry.NodeID] = rel
	}

	for newRel, node := range remoteFiles {
		oldRel, ok := oldRelByID[node.ID]
		if !ok || oldRel == newRel {
			continue
		}
		if isExcludedPath(oldRel, e.excludeDirs) || isExcludedPath(newRel, e.excludeDirs) {
			continue // as for folders; see applyRemoteFolderMoves
		}
		if _, stillLocal := localFiles[oldRel]; !stillLocal {
			continue // nothing to move locally
		}
		if _, occupied := localFiles[newRel]; occupied {
			continue // destination already exists locally -> let normal conflict handling take over
		}
		oldAbs := filepath.Join(e.folder, filepath.FromSlash(oldRel))
		newAbs := filepath.Join(e.folder, filepath.FromSlash(newRel))
		if err := os.MkdirAll(filepath.Dir(newAbs), 0o755); err != nil {
			log.Printf("move %s -> %s: %v", oldRel, newRel, err)
			continue
		}
		if err := os.Rename(oldAbs, newAbs); err != nil {
			log.Printf("move %s -> %s: %v", oldRel, newRel, err)
			continue
		}
		size := localFiles[oldRel]
		delete(localFiles, oldRel)
		localFiles[newRel] = size
		entry := e.state.Entries[oldRel]
		delete(e.state.Entries, oldRel)
		entry.RelPath = newRel
		entry.RemoteEtag = node.Etag
		e.state.Entries[newRel] = entry
		e.moved.Add(1)
		if node.isPackage() {
			log.Printf(syncLogPrefix+"→ Moved %s %s to %s", e.kinds.noun(node.PackageKind), oldRel, newRel)
		} else {
			log.Printf(syncLogPrefix+"→ Moved %s to %s", oldRel, newRel)
		}
		e.publishActivity("move", newRel)
	}
}

// rewritePrefix moves every index entry and in-memory local-tree entry rooted
// at oldRel (itself, plus anything nested under it) to the equivalent path
// under newRel. Called after a folder has already been renamed on disk, so
// this only fixes up bookkeeping: the persisted sync index (so future
// reconciles see these paths as already synced) and the buildLocalTree
// snapshots the current reconcile pass is still working from.
func (e *syncEngine) rewritePrefix(oldRel, newRel string, localDirs map[string]bool, localFiles map[string]int64) {
	matches := func(rel string) bool {
		return rel == oldRel || strings.HasPrefix(rel, oldRel+"/")
	}
	rewrite := func(rel string) string {
		if rel == oldRel {
			return newRel
		}
		return newRel + rel[len(oldRel):]
	}

	var dirKeys []string
	for rel := range localDirs {
		if matches(rel) {
			dirKeys = append(dirKeys, rel)
		}
	}
	for _, rel := range dirKeys {
		delete(localDirs, rel)
		localDirs[rewrite(rel)] = true
	}

	var fileKeys []string
	for rel := range localFiles {
		if matches(rel) {
			fileKeys = append(fileKeys, rel)
		}
	}
	for _, rel := range fileKeys {
		size := localFiles[rel]
		delete(localFiles, rel)
		localFiles[rewrite(rel)] = size
	}

	var folderKeys []string
	for rel := range e.state.Folders {
		if matches(rel) {
			folderKeys = append(folderKeys, rel)
		}
	}
	for _, rel := range folderKeys {
		delete(e.state.Folders, rel)
		e.state.Folders[rewrite(rel)] = true
	}

	var folderIDKeys []string
	for rel := range e.state.FolderIDs {
		if matches(rel) {
			folderIDKeys = append(folderIDKeys, rel)
		}
	}
	for _, rel := range folderIDKeys {
		id := e.state.FolderIDs[rel]
		delete(e.state.FolderIDs, rel)
		e.state.FolderIDs[rewrite(rel)] = id
	}

	var entryKeys []string
	for rel := range e.state.Entries {
		if matches(rel) {
			entryKeys = append(entryKeys, rel)
		}
	}
	for _, rel := range entryKeys {
		entry := e.state.Entries[rel]
		delete(e.state.Entries, rel)
		newKey := rewrite(rel)
		entry.RelPath = newKey
		e.state.Entries[newKey] = entry
	}
}

// reconcileAll performs a full two-way reconciliation between the remote tree and
// the local folder. It is idempotent and safe to call repeatedly; the sync index
// ensures already-synced files do no work. Deletions push from whichever side
// removed the file to the other (a local delete trashes the file remotely; a
// remote delete/trash removes it locally); on content conflicts (both sides
// changed the same file), remote wins.
func (e *syncEngine) reconcileAll(ctx context.Context) error {
	return e.reconcileAllImpl(ctx, false, nil)
}

// reconcileLocalChanges is reconcileAll for the common case a filesystem
// watcher event triggers: changedPaths are the rel paths the watcher actually
// reported since the debounce worker last drained them (see markLocalChange/
// drainLocalChanges in runSyncLoop), letting the local-tree-fetch step below
// patch just those instead of a full filepath.WalkDir of the whole sync
// folder. Falls back to that full walk on its own the first time it's ever
// called (localTreeValid starts false), so callers don't need to special-case
// a cold cache.
func (e *syncEngine) reconcileLocalChanges(ctx context.Context, changedPaths []string) error {
	return e.reconcileAllImpl(ctx, false, changedPaths)
}

// reconcileAllImpl is reconcileAll's actual body. forceFullWalk, when true,
// makes both the remote- and local-tree-fetch steps below always perform a
// real walk — a recursive GET .../children of every folder, and a real
// filepath.WalkDir of the sync folder — bypassing remoteTreeCache and
// localTreeFiles/localTreeDirs entirely. Set only by forceReconcile, for its
// periodic backstop pass: the remote hard-deletes /check-updates can never
// report (see forceReconcile's doc comment), and, symmetrically, any local
// change a watcher gap (a dropped inotify event, a watch that failed to
// register in time, running in poll-only mode) might have missed.
// changedPaths is the local-tree-fetch counterpart of forceFullWalk's remote
// side when it's false: the rel paths known to have changed locally this
// round (nil when none are known, e.g. a pass triggered purely by a remote
// change). Deliberately parameters rather than shared engine fields: this
// method's own e.mu below only serializes the body, not however a caller
// decided to invoke it, and forceReconcile runs on a different goroutine than
// the debounce worker — a field set outside the lock could race a concurrent
// call reading it inside the lock.
func (e *syncEngine) reconcileAllImpl(ctx context.Context, forceFullWalk bool, changedPaths []string) (err error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if err := e.checkInterrupted(ctx); err != nil {
		return err
	}

	if dirs := e.pendingExcludeDirs.Swap(nil); dirs != nil {
		e.excludeDirs = *dirs
	}
	e.reconcileExcludeDirsChange()

	// wasConverged records whether the *previous* pass ran its file pass (3,
	// below) to completion. e.filesConverged itself is set false the instant
	// this pass starts and only flips back to true once this pass's own file
	// pass finishes without being interrupted — see the scoping decision in
	// pass 3 for why an incomplete prior pass forces this one to fall back to
	// the full key union: a file left unprocessed by an aborted pass (a mid-
	// batch pause, a context cancellation) won't reappear in any future
	// incremental delta or watcher event, since nothing about it changes
	// again, so only a full scan is guaranteed to still notice it.
	wasConverged := e.filesConverged
	e.filesConverged = false

	e.setState("syncing")
	defer func() {
		// errSessionExpired ends the whole sync loop (see runStorageSync), so
		// surfacing it as a lingering "error" status would be misleading —
		// the process is shutting down, not stuck. A context cancellation
		// (Ctrl+C/SIGTERM interrupting mid-reconcile) is shutting down for the
		// same reason, so it gets the same treatment. errPausedMidPass gets it
		// too: the pass was interrupted on purpose, not broken.
		if err != nil && !errors.Is(err, errSessionExpired) && !errors.Is(err, errPausedMidPass) && ctx.Err() == nil {
			e.setSyncError(err)
		} else if err == nil {
			e.setSynced()
		}
	}()

	var remoteFiles, remoteFolders map[string]storageNode
	var folderID map[string]string
	// remoteIncremental is true when this pass knows the *complete* set of
	// remote files that changed (nothing changed at all, or a bounded delta
	// was patched in) rather than having just rebuilt the tree from a real
	// walk. Combined with localIncremental below to decide whether pass 3 can
	// scope itself to just the affected rels or must fall back to the full
	// union it's always been correct to use — see that pass's own comment.
	var remoteIncremental bool
	var remoteAffected []string
	fetchRemote := func() error {
		// Reuse the last full remote tree walk when a cheap /check-updates
		// probe confirms nothing has changed remotely since it was
		// captured, rather than paying for a full recursive
		// GET .../children walk of every folder on every single reconcile
		// — including ones triggered purely by a local filesystem change
		// (see the debounce worker in runSyncLoop), where the remote side
		// is almost always untouched. When something *did* change but it's a
		// small enough delta to fit checkUpdatesDelta's page budget, patch
		// the cached tree with applyRemoteDelta instead of falling back to a
		// walk — that's the common case of a handful of edits landing
		// elsewhere. See remoteTreeCache's doc comment for why reuse is
		// safe, and forceFullWalk's for the one case that must bypass all of
		// this.
		var walkSeed int64
		haveSeed := false
		// A changed package-kind registry can rename pointers (a kind's
		// extension), so it takes a walk to name every package afresh;
		// applyRemoteFileMoves then renames the pointers locally, and nothing
		// is sent to Brick.
		kindsChanged := e.kinds.refreshIfStale(ctx)
		if !forceFullWalk && !kindsChanged && e.remoteTreeAsOf > 0 {
			deltaNodes, serverTime, tooMany, checkErr := e.sc.checkUpdatesDelta(ctx, e.remoteTreeAsOf)
			if checkErr == nil && !tooMany && e.kinds.ensureKnown(ctx, packageKindsIn(deltaNodes)) {
				// The delta met a kind the registry didn't list, and the
				// registry changed: walk, as above.
				walkSeed, haveSeed = serverTime, true
			} else if checkErr == nil && !tooMany {
				if len(deltaNodes) > 0 {
					remoteAffected = e.applyRemoteDelta(deltaNodes)
				}
				remoteFiles, remoteFolders, folderID = e.remoteTreeFiles, e.remoteTreeFolders, e.remoteTreeFolderID
				e.remoteTreeAsOf = serverTime
				remoteIncremental = true
				return nil
			}
			if checkErr == nil && tooMany && !haveSeed {
				// Too big a backlog to patch safely -> a real walk is needed
				// below, but this probe's serverTime still seeds the
				// refreshed cache, sparing a second request just to ask the
				// same question again.
				walkSeed, haveSeed = serverTime, true
			}
			// A failed probe falls through to a real walk too: the cache
			// can't be trusted without being able to ask whether it's still
			// valid.
		}
		if !haveSeed {
			if serverTime, stErr := e.sc.serverNow(ctx); stErr == nil {
				walkSeed, haveSeed = serverTime, true
			}
		}

		var buildErr error
		remoteFiles, remoteFolders, folderID, buildErr = e.buildRemoteTree(ctx)
		if buildErr != nil {
			return buildErr
		}
		e.remoteTreeFiles, e.remoteTreeFolders, e.remoteTreeFolderID = remoteFiles, remoteFolders, folderID
		e.remoteTreeIDToRel = buildRemoteIDIndex(remoteFiles, remoteFolders)
		if haveSeed {
			e.remoteTreeAsOf = walkSeed
		} else {
			// Couldn't establish a safe "as of" timestamp for this walk (the
			// serverNow probe also failed) -> don't cache it, so the next
			// reconcile pays for a fresh walk too rather than trusting an
			// unstamped snapshot.
			e.remoteTreeAsOf = 0
		}
		return nil
	}
	if e.wrapFetchRemote != nil {
		err = e.wrapFetchRemote(fetchRemote)
	} else {
		err = fetchRemote()
	}
	if err != nil {
		return err
	}

	// A client from before packages synced each package's assets as a local
	// folder; clean that up before the local tree is read, so no pass mistakes
	// the assets for files deleted on either side (see migratePackageFolders).
	if _, changedDisk := e.migratePackageFolders(remoteFiles, e.localTreeFiles, false); changedDisk {
		e.localTreeValid = false
	}

	var localFiles map[string]int64
	var localDirs map[string]bool
	// localIncremental mirrors remoteIncremental above, for the local side:
	// true when localFiles/localDirs were refreshed by patching just the
	// watcher-reported changedPaths rather than a full walk.
	var localIncremental bool
	var localAffected []string
	// verifiedIdentical is set inside compareLocal, right alongside
	// buildLocalTree — see the comment in there for why. Read at the file
	// reconcile pass below.
	var verifiedIdentical map[string]bool
	compareLocal := func() error {
		if !forceFullWalk && e.localTreeValid {
			// The watcher already told us exactly what changed (see
			// markLocalChange/drainLocalChanges in runSyncLoop) -> patch the
			// cached local tree for just those paths instead of a full
			// filepath.WalkDir of the whole sync folder on every single
			// reconcile, mirroring how fetchRemote avoids a full remote walk
			// above. changedPaths is nil (not just empty) for a pass
			// triggered purely by a remote change, which is a no-op patch:
			// the cache is already correct.
			localAffected = e.applyLocalChanges(changedPaths)
			localFiles, localDirs = e.localTreeFiles, e.localTreeDirs
			localIncremental = true
		} else {
			var buildErr error
			localFiles, localDirs, buildErr = e.buildLocalTree()
			if buildErr != nil {
				return buildErr
			}
			e.localTreeFiles, e.localTreeDirs, e.localTreeValid = localFiles, localDirs, true
		}
		// A file present on both sides with no sync-state entry — whether
		// that's because this is the account's very first sync, or because
		// the state file was reset/lost, or a folder was repopulated from
		// another already-synced device after onboarding — would otherwise
		// always be blindly transferred (per e.conflictMode on a true first
		// sync, or "remote wins" otherwise; see reconcileFile). Check up
		// front, once, whether such files are already byte-identical to
		// their remote counterpart (by comparing content-MD5 the remote tree
		// walk above already returned — no extra request) so the transfer
		// can be skipped.
		//
		// Deliberately grouped into this same step rather than run
		// separately afterward: hashing every candidate file's full content
		// is the CPU-heavy half of "comparing local files with folder
		// tree" (buildLocalTree itself is just a directory walk), so
		// running it after wrapCompareLocal's spinner has already reported
		// "done" would make that done a lie — the visible CPU spike from
		// hashing would land after the step claimed to be finished.
		verifiedIdentical = e.verifyUnsyncedFileMatches(remoteFiles, localFiles)
		return nil
	}
	if e.wrapCompareLocal != nil {
		err = e.wrapCompareLocal(compareLocal)
	} else {
		err = compareLocal()
	}
	if err != nil {
		return err
	}

	// 0. Mirror server-side moves/renames (same node ID, different path) with a
	//    local os.Rename instead of letting the passes below tear down the old
	//    path and redownload everything at the new one. Mutates localFiles/
	//    localDirs and the sync index in place so every later pass sees a tree
	//    that already agrees on the new paths.
	e.applyRemoteFolderMoves(remoteFolders, localDirs, localFiles)
	e.applyRemoteFileMoves(remoteFiles, localFiles)

	// 0b. Act on pointer files that are new locally: a pointer moved, renamed
	//     or copied moves, renames or copies its package in Brick (see
	//     reconcileLocalPointers). Before pass 1, so a pointer carried along
	//     with a folder moved locally moves its package out of the old folder
	//     before that folder is trashed; and before pass 3, so a pointer that
	//     moved is never read as one deleted. Scoped like pass 3 below.
	scoped := remoteIncremental && localIncremental && wasConverged
	var pointerCandidates []string
	if scoped {
		pointerCandidates = append([]string{}, localAffected...)
	}
	pointersFailed, err := e.reconcileLocalPointers(ctx, pointerCandidates, remoteFiles, localFiles, localDirs, remoteFolders, folderID)
	if err != nil {
		return err
	}

	// 1. Detect previously-synced folders that are now missing locally -> the
	//    user deleted them -> push the removal to the server as a soft-delete
	//    (trash), the folder counterpart of deleteRemoteFile for files. The
	//    server cascades a folder delete to its whole subtree, so once a
	//    folder is trashed we prune that subtree from remoteFolders/
	//    remoteFiles/folderID (and the matching index entries) instead of
	//    letting later passes redundantly re-process each descendant.
	//    Shallowest-first, skipping any folder already covered by an ancestor's
	//    cascade in this same pass.
	var deletedDirs []string
	for rel := range e.state.Folders {
		if isExcludedPath(rel, e.excludeDirs) {
			continue // missing locally because it's excluded, not because the user deleted it
		}
		if _, ok := remoteFolders[rel]; !ok {
			continue // already gone remotely; handled by the gone-folder pass below
		}
		if localDirs[rel] {
			continue // still present locally
		}
		deletedDirs = append(deletedDirs, rel)
	}
	sort.Slice(deletedDirs, func(i, j int) bool {
		return strings.Count(deletedDirs[i], "/") < strings.Count(deletedDirs[j], "/")
	})
	handledDeletes := map[string]bool{}
	for _, rel := range deletedDirs {
		if err := e.checkInterrupted(ctx); err != nil {
			return err
		}
		if isUnderAny(rel, handledDeletes) {
			continue
		}
		if err := e.sc.delete(ctx, remoteFolders[rel].ID); err != nil {
			if errors.Is(err, errSessionExpired) {
				return err
			}
			log.Printf("delete folder %s: %v", rel, err)
			continue
		}
		handledDeletes[rel] = true
		e.pruneRemoteSubtree(rel, remoteFolders, remoteFiles, folderID)
		e.deleted.Add(1)
		log.Printf(syncLogPrefix+"🗑  Trashed folder %s (deleted locally)", rel)
		e.publishActivity("trash-folder", rel)
	}

	// 2. Create missing local directories for remote folders, and record every
	//    remote folder in the index so later passes can recognise which local
	//    folders were once synced. Excluded folders are recorded (so pass 1's
	//    "missing locally because it's excluded" check above has something to
	//    match against) but never created on disk — that's the whole point of
	//    excluding them.
	for rel, node := range remoteFolders {
		if !isExcludedPath(rel, e.excludeDirs) {
			if err := os.MkdirAll(filepath.Join(e.folder, filepath.FromSlash(rel)), 0o755); err != nil {
				log.Printf("mkdir %s: %v", rel, err)
			} else {
				// Keep localTreeDirs (potentially the persistent cache, not a
				// fresh walk — see compareLocal) in step with a directory this
				// pass just created or confirmed exists, the same reason
				// downloadFile patches localFiles/localDirs directly instead
				// of relying on a future walk to notice.
				localDirs[rel] = true
			}
		}
		e.state.Folders[rel] = true
		e.state.FolderIDs[rel] = node.ID
	}

	// 3. Reconcile every file the union of remote, local and index keys could
	//    have something to say about. File uploads create any missing remote
	//    parent folders on demand (see ensureRemoteFolder), so this runs
	//    before the folder push/delete passes.
	//
	//    Using the full union is always correct — reconcileFile is a no-op
	//    for any rel nothing actually changed for — but paying to hash every
	//    file present on both sides just to confirm that is exactly the cost
	//    this method exists to avoid for the common case. When both sides
	//    know the *complete* set of files that could have changed this round
	//    (remoteIncremental: nothing changed remotely, or a bounded delta was
	//    patched in; localIncremental: the watcher's changedPaths were
	//    patched in) *and* the last pass that ran actually finished
	//    (wasConverged) — scope this one to just remoteAffected ∪
	//    localAffected instead. Any other rel is, by construction, unchanged
	//    on both sides since the last pass that already reconciled it, so
	//    skipping it here loses nothing. wasConverged matters because a
	//    prior pass that was interrupted (a mid-batch pause, a context
	//    cancellation) can leave already-known files not yet processed, and
	//    those won't reappear in any future delta or watcher event since
	//    nothing about them changes again — only a full scan is guaranteed to
	//    still notice them. Falls back to the full union whenever any of that
	//    isn't true — exactly reconcileAll's behavior before this scoping
	//    existed.
	keys := map[string]struct{}{}
	if scoped {
		for _, rel := range remoteAffected {
			keys[rel] = struct{}{}
		}
		for _, rel := range localAffected {
			keys[rel] = struct{}{}
		}
	} else {
		for k := range remoteFiles {
			keys[k] = struct{}{}
		}
		for k := range localFiles {
			keys[k] = struct{}{}
		}
		for k := range e.state.Entries {
			keys[k] = struct{}{}
		}
	}
	filesFailed := pointersFailed
	for rel := range keys {
		if err := e.checkInterrupted(ctx); err != nil {
			return err
		}
		if err := e.reconcileFile(ctx, rel, remoteFiles, localFiles, localDirs, remoteFolders, folderID, verifiedIdentical); err != nil {
			if errors.Is(err, errSessionExpired) {
				return err
			}
			filesFailed = true
			logSyncErr(err, "sync %s: %v", rel, err)
		}
	}
	// Every currently-known file has now been reconciled, so the next pass may
	// safely trust a scoped affected-rels set again (see wasConverged) — unless
	// one of them failed. A failed transfer is in exactly the same position as
	// a file an interrupted pass never reached: nothing about it changes again,
	// so it appears in no later delta and no later watcher event, and only a
	// full-union pass comes back to it. Leaving this false is what keeps the
	// retry-on-next-pass that the full union used to provide for free.
	e.filesConverged = !filesFailed

	// 4. Push genuinely new local folders (not on the server and never synced).
	//    This is what carries up empty directories the user just created; folders
	//    that hold new files were already created during the file pass.
	for rel := range localDirs {
		if err := e.checkInterrupted(ctx); err != nil {
			return err
		}
		if _, ok := remoteFolders[rel]; ok {
			continue
		}
		if e.state.Folders[rel] {
			continue // was synced before -> server deletion, handled in pass 5
		}
		if _, err := e.ensureRemoteFolder(ctx, rel, remoteFolders, folderID); err != nil {
			if errors.Is(err, errSessionExpired) {
				return err
			}
			log.Printf("create folder %s: %v", rel, err)
		}
	}

	// 5. Remove local folders that were synced before but are now gone from the
	//    server (deepest first, so children empty out before their parents). We
	//    only remove empty directories: a folder still holding new local content
	//    is dropped from the index instead, so the next pass re-pushes it rather
	//    than deleting unsynced work.
	var goneDirs []string
	for rel := range e.state.Folders {
		if _, ok := remoteFolders[rel]; !ok {
			goneDirs = append(goneDirs, rel)
		}
	}
	sort.Slice(goneDirs, func(i, j int) bool {
		return strings.Count(goneDirs[i], "/") > strings.Count(goneDirs[j], "/")
	})
	for _, rel := range goneDirs {
		delete(e.state.Folders, rel)
		delete(e.state.FolderIDs, rel)
		if isIgnoredPath(rel) {
			continue // synced before its name was ignored; leave the local copy be
		}
		abs := filepath.Join(e.folder, filepath.FromSlash(rel))
		info, err := os.Stat(abs)
		if err != nil {
			continue // already gone locally
		}
		if !info.IsDir() {
			continue
		}
		if err := os.Remove(abs); err != nil {
			if !os.IsNotExist(err) {
				// Non-empty (holds new local content) -> leave it; having dropped
				// it from the index, pass 4 will re-push it on the next run.
				log.Printf("keeping %s: %v", rel, err)
			}
			continue
		}
		delete(localDirs, rel)
		e.deleted.Add(1)
		log.Printf(syncLogPrefix+"🗑  Removed folder %s (deleted on server)", rel)
		e.publishActivity("remove-folder", rel)
	}

	e.saveStateLocked()
	// Cleared here, on genuine completion, rather than unconditionally by the
	// caller right after the first call: an initial sync that gets aborted
	// mid-pass by errPausedMidPass must NOT flip this early, or files left
	// over from that aborted pass would fall through to ordinary
	// last-writer-wins on resume instead of the conflict mode chosen during
	// onboarding (see applyFirstSyncConflict). Redundant to set on every
	// later call once it's already false.
	e.firstSync = false
	return nil
}

// cursor returns the incremental-sync cursor (server clock of the last
// successful poll), read under the same lock reconcileAll uses so it never
// races a state save.
func (e *syncEngine) cursor() int64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.state.ServerTime
}

// setCursor advances the incremental-sync cursor and persists it. The cursor
// only ever moves forward: a stale value from a concurrent path can't rewind
// it and cause the next poll to re-scan work already applied.
func (e *syncEngine) setCursor(serverTime int64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if serverTime > e.state.ServerTime {
		e.state.ServerTime = serverTime
		e.saveStateLocked()
	}
}

// pollRemoteChanges is the periodic remote check. In one request it asks whether
// anything the caller can see changed since the last poll; only when something
// did does it run a full reconcile — whose *complete* remote snapshot is what
// safely resolves deletions, which a partial delta can't. The cursor is
// advanced to the server clock the check observed, but only after a triggered
// reconcile succeeds, so a failed reconcile is simply retried on the next tick
// rather than silently skipping the changes. reconciled reports whether a
// reconcile ran, so the caller can refresh filesystem watches for any new dirs.
func (e *syncEngine) pollRemoteChanges(ctx context.Context) (reconciled bool, err error) {
	changed, serverTime, err := e.sc.checkUpdates(ctx, e.cursor())
	if err != nil {
		return false, err
	}
	if !changed {
		e.setCursor(serverTime)
		return false, nil
	}
	if err := e.reconcileAll(ctx); err != nil {
		return false, err
	}
	e.setCursor(serverTime)
	return true, nil
}

// forceReconcile runs a full reconcile unconditionally — the periodic backstop
// that catches what the incremental paths on either side can't: remotely, a
// hard delete (a permanently deleted or purged node leaves no row for
// check-updates to ever report); locally, anything a filesystem watcher gap
// might have missed (a dropped inotify event, a race between a watch being
// added and a file landing in a brand-new directory, or running in poll-only
// mode because no watcher could be created at all — see newWatcherWithRetry).
// Forces a real remote tree walk and a real local directory walk rather than
// letting reconcileAllImpl reuse remoteTreeCache/localTreeFiles via their own
// incremental checks, which are exactly the kind of check that can't see
// either failure mode — this pass exists specifically to not be satisfied by
// one. The cursor is seeded from the server clock captured just before the
// walk, so a change that lands mid-walk still has a timestamp at or after it
// and is caught next poll.
func (e *syncEngine) forceReconcile(ctx context.Context) error {
	serverTime, stErr := e.sc.serverNow(ctx)
	if stErr != nil {
		// Non-fatal: reconcile anyway, just don't advance the cursor. The next
		// poll continues from the existing cursor.
		serverTime = 0
	}
	if err := e.reconcileAllImpl(ctx, true, nil); err != nil {
		return err
	}
	if serverTime > 0 {
		e.setCursor(serverTime)
	}
	return nil
}

// pruneRemoteSubtree removes rel (a folder) and everything nested under it from
// the in-memory remote tree and the sync index, after the server has soft-
// deleted that folder (which cascades to its descendants). This keeps the rest
// of reconcileAll from redundantly re-processing files and folders that are
// already gone.
func (e *syncEngine) pruneRemoteSubtree(rel string, remoteFolders, remoteFiles map[string]storageNode, folderID map[string]string) {
	prefix := rel + "/"
	if n, ok := remoteFolders[rel]; ok {
		delete(e.remoteTreeIDToRel, n.ID)
	}
	delete(remoteFolders, rel)
	delete(folderID, rel)
	delete(e.state.Folders, rel)
	delete(e.state.FolderIDs, rel)
	for k, n := range remoteFolders {
		if strings.HasPrefix(k, prefix) {
			delete(e.remoteTreeIDToRel, n.ID)
			delete(remoteFolders, k)
			delete(folderID, k)
			delete(e.state.Folders, k)
			delete(e.state.FolderIDs, k)
		}
	}
	for k, n := range remoteFiles {
		if strings.HasPrefix(k, prefix) {
			delete(e.remoteTreeIDToRel, n.ID)
			delete(remoteFiles, k)
			delete(e.state.Entries, k)
		}
	}
}

// isUnderAny reports whether rel is nested inside any path in handled.
func isUnderAny(rel string, handled map[string]bool) bool {
	for h := range handled {
		if strings.HasPrefix(rel, h+"/") {
			return true
		}
	}
	return false
}

// queueExcludeDirs hands the engine a new excludeDirs list, which the next
// reconcile pass adopts. The caller should then trigger a pass.
func (e *syncEngine) queueExcludeDirs(dirs []string) {
	dirs = slices.Clone(dirs)
	e.pendingExcludeDirs.Store(&dirs)
}

// reconcileExcludeDirsChange brings the sync index in line with an
// excludeDirs change since it was last reconciled: one made mid-session via
// PATCH /settings, or between runs by 'brick sync -s' or a config
// edit. Must be called with e.mu held, before anything reads the index.
//
// While a folder is excluded the index keeps recording it: pass 2 records
// the remote folder even though it's never created locally, and
// reconcileExcludedFile records each file with whichever sides it exists on.
// Once the folder is un-excluded, an entry for a folder or file missing
// locally would read as "synced before, deleted locally since" and get
// trashed on the server, and a file entry with no remote node as "deleted
// remotely" and get removed locally. So those entries are dropped, leaving
// the paths looking new, to be downloaded or uploaded instead. Entries for
// files on both sides stay: they're current, and spare a re-transfer.
//
// Any change also forces the next file pass over every path, since an
// un-exclude changes nothing an incremental pass would otherwise notice.
func (e *syncEngine) reconcileExcludeDirsChange() {
	prev := e.state.ExcludeDirs
	if slices.Equal(prev, e.excludeDirs) {
		return
	}
	e.state.ExcludeDirs = slices.Clone(e.excludeDirs)
	e.filesConverged = false
	e.localTreeValid = false

	unexcluded := func(rel string) bool {
		return isExcludedPath(rel, prev) && !isExcludedPath(rel, e.excludeDirs)
	}
	missingLocally := func(rel string) bool {
		_, err := os.Lstat(filepath.Join(e.folder, filepath.FromSlash(rel)))
		return errors.Is(err, fs.ErrNotExist)
	}
	for rel := range e.state.Folders {
		if unexcluded(rel) && missingLocally(rel) {
			delete(e.state.Folders, rel)
			delete(e.state.FolderIDs, rel)
		}
	}
	for rel, entry := range e.state.Entries {
		if unexcluded(rel) && (entry.NodeID == "" || missingLocally(rel)) {
			delete(e.state.Entries, rel)
		}
	}
}

// isExcludedPath reports whether rel (a slash-separated path relative to the
// sync folder) is one of excludeDirs or nested below one of them.
func isExcludedPath(rel string, excludeDirs []string) bool {
	for _, dir := range excludeDirs {
		dir = strings.Trim(filepath.ToSlash(dir), "/")
		if dir == "" {
			continue
		}
		if rel == dir || strings.HasPrefix(rel, dir+"/") {
			return true
		}
	}
	return false
}

// verifyUnsyncedFileMatches checks, for every file present on both sides with
// no sync-state entry (the case reconcileFile would otherwise resolve by
// blind transfer — per e.conflictMode on a true first sync, or "remote wins"
// on any later pass — see reconcileFile), whether its content already matches
// the specific remote file at that path — so a folder that ends up holding
// files with no sync-state entry (the account's very first sync, the state
// file having been reset, or files copied in from another already-synced
// device well after onboarding) doesn't pay to re-transfer every one of them
// just to record them as synced.
//
// This costs no extra request: the remote tree walk that produced
// remoteFiles (buildRemoteTree, backed by GET .../children) already returns
// each node's own stored content-MD5 (storageNode.ContentMD5), so verifying
// is just hashing the local file and comparing two strings. There is nothing
// a dedicated existence lookup could add here — this candidate's remote node
// is already known by ID, not merely "some file somewhere with this hash",
// and a node with no stored MD5 of its own would never be found by such a
// lookup either.
//
// Returns the set of rel paths confirmed identical. A rel's absence from the
// returned set is not proof its content differs: the remote node may simply
// have no stored MD5 to compare against (a file uploaded before content-MD5
// support existed, or whose resumable chunks arrived out of order) — callers
// must keep falling back to the ordinary resolution for those.
func (e *syncEngine) verifyUnsyncedFileMatches(remoteFiles map[string]storageNode, localFiles map[string]int64) map[string]bool {
	var verified map[string]bool
	for rel := range localFiles {
		if isExcludedPath(rel, e.excludeDirs) {
			continue // reconcileExcludedFile handles these, never the conflict case
		}
		remoteNode, hasRemote := remoteFiles[rel]
		if !hasRemote || remoteNode.ContentMD5 == "" {
			continue
		}
		if _, hasEntry := e.state.Entries[rel]; hasEntry {
			continue
		}
		abs := filepath.Join(e.folder, filepath.FromSlash(rel))
		h, err := hashFileMD5(abs)
		if err != nil {
			continue // unreadable right now -> let the ordinary path handle/report it
		}
		if h == remoteNode.ContentMD5 {
			if verified == nil {
				verified = map[string]bool{}
			}
			verified[rel] = true
		}
	}
	return verified
}

// dryRunClassify is the read-only counterpart of reconcileFile's decision
// tree, used by `brick sync --dry-run` to report what a real pass would do to
// rel without doing it. It mirrors reconcileFile's cases one-for-one (folder
// plumbing aside — a dry run reports file-level transfers, not the remote
// parent folders an upload would create on demand) and must be kept in sync
// with it if that logic ever changes.
//
// Returns ok=false for a path reconcileFile would leave untouched: excluded,
// already in sync, verified identical with nothing to record, or gone on both
// sides.
func dryRunClassify(e *syncEngine, rel string, remoteFiles map[string]storageNode, localFiles map[string]int64, verifiedIdentical map[string]bool) (label string, ok bool) {
	if isExcludedPath(rel, e.excludeDirs) {
		return "", false
	}
	if label, ok, handled := e.dryRunPackageLabel(rel, remoteFiles, localFiles); handled {
		return label, ok
	}

	abs := filepath.Join(e.folder, filepath.FromSlash(rel))
	remoteNode, hasRemote := remoteFiles[rel]
	_, localExists := localFiles[rel]
	entry, hasEntry := e.state.Entries[rel]

	switch {
	case hasRemote && !localExists:
		if hasEntry {
			return "To be deleted remotely. Removed locally.", true
		}
		return "To be downloaded. Exists remotely but not locally.", true

	case !hasRemote && localExists:
		if hasEntry {
			if localHash, err := hashFile(abs); err == nil && entry.LocalHash == localHash {
				return "To be removed locally. Deleted on the server.", true
			}
		}
		return "To be uploaded. Exists locally but not remotely.", true

	case hasRemote && localExists:
		localHash, err := hashFile(abs)
		if err != nil {
			return fmt.Sprintf("Could not be checked: %v", err), true
		}
		remoteChanged := !hasEntry || entry.RemoteEtag != remoteNode.Etag
		localChanged := !hasEntry || entry.LocalHash != localHash
		switch {
		case !remoteChanged && !localChanged:
			return "", false // already in sync
		case !hasEntry && verifiedIdentical[rel]:
			return "", false // confirmed identical via md5, nothing to transfer
		case !hasEntry:
			// No sync history and content unverifiable either way (no stored
			// MD5 on one side, or the two just genuinely differ) — reconcileFile
			// resolves this per e.conflictMode, but only on a true first sync;
			// afterwards it's a plain remote-wins, same as any other
			// remote-changed file below.
			verb := "downloaded"
			if e.firstSync {
				switch e.conflictMode {
				case "brick":
					verb = "uploaded"
				case "copy":
					verb = "kept as both copies (local renamed aside)"
				}
			}
			return fmt.Sprintf("To be %s. Exists both locally and remotely but lacks MD5 checksum.", verb), true
		case localChanged && !remoteChanged:
			return "To be uploaded. Local copy changed since last sync.", true
		default:
			return "To be downloaded. Remote copy changed since last sync.", true
		}

	default:
		return "", false // gone on both sides
	}
}

// reconcileFile applies the per-path reconciliation rules: creates, updates and
// deletes push from whichever side changed to the other; on a genuine content
// conflict (both sides changed the same file), remote wins.
func (e *syncEngine) reconcileFile(ctx context.Context, rel string, remoteFiles map[string]storageNode, localFiles map[string]int64, localDirs map[string]bool, remoteFolders map[string]storageNode, folderID map[string]string, verifiedIdentical map[string]bool) error {
	if isExcludedPath(rel, e.excludeDirs) {
		return e.reconcileExcludedFile(rel, remoteFiles, localFiles)
	}
	if handled, err := e.reconcilePackageFile(ctx, rel, remoteFiles, localFiles, localDirs); handled {
		return err
	}

	abs := filepath.Join(e.folder, filepath.FromSlash(rel))
	remoteNode, hasRemote := remoteFiles[rel]
	_, localExists := localFiles[rel]
	entry, hasEntry := e.state.Entries[rel]

	switch {
	case hasRemote && !localExists:
		if hasEntry {
			// Was synced before and is now gone locally -> the user deleted it ->
			// push that removal to the server as a soft-delete (trash).
			return e.deleteRemoteFile(ctx, rel, remoteNode.ID)
		}
		// Remote-only, never synced locally -> download.
		return e.downloadFile(ctx, rel, remoteNode, localFiles, localDirs)

	case !hasRemote && localExists:
		localHash, err := hashFile(abs)
		if err != nil {
			return err
		}
		if hasEntry && entry.LocalHash == localHash {
			// Deleted on server, unchanged locally -> remote wins, remove local.
			if err := os.Remove(abs); err != nil && !os.IsNotExist(err) {
				return err
			}
			delete(localFiles, rel)
			delete(e.state.Entries, rel)
			e.deleted.Add(1)
			log.Printf(syncLogPrefix+"🗑  Removed %s (deleted on server)", rel)
			e.publishActivity("remove", rel)
			return nil
		}
		// Local-only new file (or locally changed after a server delete) -> upload.
		if e.isUnsyncablePointer(rel, localFiles) {
			if hasEntry {
				delete(e.state.Entries, rel)
			}
			return nil
		}
		return e.uploadNewFile(ctx, rel, remoteFolders, folderID)

	case hasRemote && localExists:
		localHash, err := hashFile(abs)
		if err != nil {
			return err
		}
		remoteChanged := !hasEntry || entry.RemoteEtag != remoteNode.Etag
		localChanged := !hasEntry || entry.LocalHash != localHash
		switch {
		case !remoteChanged && !localChanged:
			return nil // in sync
		case !hasEntry && verifiedIdentical[rel]:
			// No local record of this file being synced, but the server's
			// content-MD5 lookup confirms it's byte-identical to the remote
			// file at this exact path (see verifyUnsyncedFileMatches) ->
			// nothing to transfer, just record it as synced. Applies whether
			// or not this is the account's very first sync: a folder can end
			// up holding files with no sync-state entry well after onboarding
			// too — e.g. the state file was reset, or files were copied in
			// from another already-synced device.
			// Deliberately silent: this is normal steady-state (everything
			// pre-existing that already matches), not an event worth a log
			// line or an activity-feed entry — those are reserved for files
			// actually transferred. On a folder copied over from another
			// device this can be nearly every file, and logging each one
			// would drown out the handful that actually needed syncing.
			e.state.Entries[rel] = SyncEntry{
				RelPath:    rel,
				NodeID:     remoteNode.ID,
				RemoteEtag: remoteNode.Etag,
				LocalHash:  localHash,
				LocalSize:  localFiles[rel],
				SyncedAt:   time.Now(),
			}
			return nil
		case e.firstSync && !hasEntry:
			// Present on both sides with no prior sync history and not
			// verified identical above: this is the pre-existing-folder
			// conflict the onboarding wizard asked about.
			if e.conflictMode != "device" && e.isUnsyncablePointer(rel, localFiles) {
				return e.downloadFile(ctx, rel, remoteNode, localFiles, localDirs)
			}
			return e.applyFirstSyncConflict(ctx, rel, remoteNode, localFiles, localDirs, remoteFolders, folderID)
		case localChanged && !remoteChanged:
			if e.isUnsyncablePointer(rel, localFiles) {
				return nil // Brick's copy stays; the pointer is reported and left alone
			}
			return e.replaceFile(ctx, rel, remoteNode.ID)
		default:
			// remote changed (with or without a local change) -> remote wins.
			return e.downloadFile(ctx, rel, remoteNode, localFiles, localDirs)
		}

	default:
		// Gone on both sides — drop the stale index entry.
		if hasEntry {
			delete(e.state.Entries, rel)
		}
		return nil
	}
}

// reconcileExcludedFile handles a path under a configured excludeDirs entry:
// it is never uploaded, downloaded, or logged. The index entry is kept
// purely so a file that hasn't changed since the last pass is recognized
// without re-hashing it on every reconcile pass.
func (e *syncEngine) reconcileExcludedFile(rel string, remoteFiles map[string]storageNode, localFiles map[string]int64) error {
	remoteNode, hasRemote := remoteFiles[rel]
	_, localExists := localFiles[rel]
	entry, hasEntry := e.state.Entries[rel]

	if !hasRemote && !localExists {
		if hasEntry {
			delete(e.state.Entries, rel)
		}
		return nil
	}

	var localHash string
	if localExists {
		abs := filepath.Join(e.folder, filepath.FromSlash(rel))
		h, err := hashFile(abs)
		if err != nil {
			return err
		}
		localHash = h
	}

	if hasEntry && entry.LocalHash == localHash && entry.RemoteEtag == remoteNode.Etag {
		return nil // nothing changed since the index entry was last written
	}

	e.state.Entries[rel] = SyncEntry{
		RelPath:    rel,
		NodeID:     remoteNode.ID,
		RemoteEtag: remoteNode.Etag,
		LocalHash:  localHash,
		SyncedAt:   time.Now(),
	}
	return nil
}

// applyFirstSyncConflict resolves a file present on both sides with no sync
// history, per the mode chosen in the onboarding wizard (e.conflictMode):
// "device" downloads the remote copy over the local one, "brick" uploads the
// local copy over the remote one, and "copy" keeps both by renaming the local
// file aside before downloading the remote one to the original path.
func (e *syncEngine) applyFirstSyncConflict(ctx context.Context, rel string, remoteNode storageNode, localFiles map[string]int64, localDirs map[string]bool, remoteFolders map[string]storageNode, folderID map[string]string) error {
	switch e.conflictMode {
	case "brick":
		return e.replaceFile(ctx, rel, remoteNode.ID)
	case "copy":
		return e.keepBothFile(ctx, rel, remoteNode, localFiles, localDirs, remoteFolders, folderID)
	default: // "device", or unset (folder was empty, so this case is unreachable in practice)
		return e.downloadFile(ctx, rel, remoteNode, localFiles, localDirs)
	}
}

// keepBothFile resolves a first-sync conflict by keeping both copies: the
// local file is renamed aside and re-uploaded as a new file, and the remote
// copy is downloaded to the original path.
func (e *syncEngine) keepBothFile(ctx context.Context, rel string, remoteNode storageNode, localFiles map[string]int64, localDirs map[string]bool, remoteFolders map[string]storageNode, folderID map[string]string) error {
	abs := filepath.Join(e.folder, filepath.FromSlash(rel))
	copyRel := dupPath(rel)
	copyAbs := filepath.Join(e.folder, filepath.FromSlash(copyRel))
	if err := os.Rename(abs, copyAbs); err != nil {
		return err
	}
	if size, ok := localFiles[rel]; ok {
		delete(localFiles, rel)
		localFiles[copyRel] = size
	}
	if err := e.downloadFile(ctx, rel, remoteNode, localFiles, localDirs); err != nil {
		return err
	}
	if err := e.uploadNewFile(ctx, copyRel, remoteFolders, folderID); err != nil {
		return err
	}
	log.Printf(syncLogPrefix+"⧉ Kept both copies of %s (as %s)", rel, copyRel)
	e.publishActivity("keep-both", rel)
	return nil
}

// dupPath returns rel with " (copy)" inserted before the file extension,
// used to keep a local file's pre-sync content under a new name.
func dupPath(rel string) string {
	dir := parentOf(rel)
	base := baseName(rel)
	ext := filepath.Ext(base)
	newBase := strings.TrimSuffix(base, ext) + " (copy)" + ext
	if dir == "" {
		return newBase
	}
	return dir + "/" + newBase
}

// downloadFile fetches node's content and writes it to rel. localFiles and
// localDirs are patched in place to reflect the write (mirroring how
// ensureRemoteFolder patches remoteFolders on the remote side) — necessary
// now that a reconcile pass may be working from the persistent
// localTreeFiles/localTreeDirs cache instead of a fresh buildLocalTree walk
// (see reconcileAllImpl's compareLocal): the filesystem watcher never reports
// this write back to the cache itself (markRecentlyWritten deliberately
// suppresses that event, to avoid it being mistaken for an independent local
// edit and echoed back as an upload), so without this the cache would never
// learn the file now exists until the next full walk.
//
// The file streams to disk rather than through memory, in one attempt: a
// download that fails is left for the next pass, as before (see
// withSingleAttempt).
func (e *syncEngine) downloadFile(ctx context.Context, rel string, node storageNode, localFiles map[string]int64, localDirs map[string]bool) error {
	e.setInFlight(rel, "download")
	defer e.clearInFlight()

	abs := filepath.Join(e.folder, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return err
	}
	e.markRecentlyWritten(abs)
	got, err := e.sc.downloadForSync(withSingleAttempt(ctx), node.ID, abs, node.SizeBytes)
	if err != nil {
		return err
	}
	etag := got.etag
	if etag == "" {
		etag = node.Etag
	}
	localFiles[rel] = got.size
	if parent := parentOf(rel); parent != "" {
		localDirs[parent] = true
	}
	e.state.Entries[rel] = SyncEntry{
		RelPath:    rel,
		NodeID:     node.ID,
		RemoteEtag: etag,
		LocalHash:  got.sha256,
		LocalSize:  got.size,
		SyncedAt:   time.Now(),
	}
	e.downloaded.Add(1)
	log.Printf(syncLogPrefix+"↓ Downloaded %s", rel)
	e.publishActivity("download", rel)
	return nil
}

// deleteRemoteFile pushes a local file removal to the server as a soft-delete
// (trash), the mirror image of downloadFile pushing a remote removal to local.
func (e *syncEngine) deleteRemoteFile(ctx context.Context, rel, nodeID string) error {
	if err := e.sc.delete(ctx, nodeID); err != nil {
		return err
	}
	delete(e.state.Entries, rel)
	e.deleted.Add(1)
	log.Printf(syncLogPrefix+"🗑  Trashed %s (deleted locally)", rel)
	e.publishActivity("trash", rel)
	return nil
}

// ensureRemoteFolder returns the server node ID for the folder at rel, creating
// it (and any missing ancestors) on demand. It records every folder it touches
// in folderID, remoteFolders and the sync index so the rest of reconcile sees a
// consistent tree. rel == "" resolves to the sync root.
func (e *syncEngine) ensureRemoteFolder(ctx context.Context, rel string, remoteFolders map[string]storageNode, folderID map[string]string) (string, error) {
	if rel == "" {
		return e.rootID, nil
	}
	if id, ok := folderID[rel]; ok {
		return id, nil
	}
	parentID, err := e.ensureRemoteFolder(ctx, parentOf(rel), remoteFolders, folderID)
	if err != nil {
		return "", err
	}
	node, err := e.sc.createFolder(ctx, parentID, baseName(rel))
	if err != nil {
		return "", err
	}
	folderID[rel] = node.ID
	remoteFolders[rel] = *node
	// The ID index has to learn about a folder we create as surely as about one
	// check-updates reports, because the two can race: if this folder is moved
	// remotely before its creation is ever reported, that delta carries only its
	// new path, with nothing to say which rel it moved *from* — so applyRemoteDelta
	// would add the new rel and leave the old one cached as a folder that no
	// longer exists. Pass 2 then recreates it on disk, and from then on two rels
	// claim this one node ID, leaving applyRemoteFolderMoves to pick between them
	// by map-iteration order and rename the folder back and forth.
	if e.remoteTreeIDToRel == nil {
		e.remoteTreeIDToRel = map[string]string{}
	}
	e.remoteTreeIDToRel[node.ID] = rel
	e.state.Folders[rel] = true
	e.state.FolderIDs[rel] = node.ID
	return node.ID, nil
}

func (e *syncEngine) uploadNewFile(ctx context.Context, rel string, remoteFolders map[string]storageNode, folderID map[string]string) error {
	e.setInFlight(rel, "upload")
	defer e.clearInFlight()

	body, size, err := openUpload(filepath.Join(e.folder, filepath.FromSlash(rel)))
	if err != nil {
		return err
	}
	defer body.Close()
	parentID, err := e.ensureRemoteFolder(ctx, parentOf(rel), remoteFolders, folderID)
	if err != nil {
		return err
	}
	node, err := e.sc.uploadStream(withSingleAttempt(ctx), parentID, baseName(rel), body, size, nil)
	if err != nil {
		return err
	}
	e.recordUpload(rel, node, body)
	log.Printf(syncLogPrefix+"↑ Uploaded %s", rel)
	e.publishActivity("upload", rel)
	return nil
}

func (e *syncEngine) replaceFile(ctx context.Context, rel, nodeID string) error {
	e.setInFlight(rel, "upload")
	defer e.clearInFlight()

	body, size, err := openUpload(filepath.Join(e.folder, filepath.FromSlash(rel)))
	if err != nil {
		return err
	}
	defer body.Close()
	node, err := e.sc.replaceStream(withSingleAttempt(ctx), nodeID, body, size, nil)
	if err != nil {
		return err
	}
	e.recordUpload(rel, node, body)
	log.Printf(syncLogPrefix+"↑ Uploaded %s (updated)", rel)
	e.publishActivity("update", rel)
	return nil
}

func (e *syncEngine) recordUpload(rel string, node *storageNode, sent *uploadBody) {
	e.state.Entries[rel] = SyncEntry{
		RelPath:    rel,
		NodeID:     node.ID,
		RemoteEtag: node.Etag,
		LocalHash:  sent.sum(),
		LocalSize:  sent.n,
		SyncedAt:   time.Now(),
	}
	e.uploaded.Add(1)
}

// uploadBody streams a file to the server, hashing what it reads so the sync
// entry records exactly the bytes sent, not what the file holds by the time
// the upload finishes. A resent request reads the body again from the start
// (see authedStreamRequest), which starts the hash over.
type uploadBody struct {
	f *os.File
	r *io.SectionReader // the file's first size bytes: what Content-Length promised
	h hash.Hash
	n int64
}

// openUpload opens path to be uploaded, returning its size.
func openUpload(path string) (*uploadBody, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, 0, err
	}
	return &uploadBody{f: f, r: io.NewSectionReader(f, 0, fi.Size()), h: sha256.New()}, fi.Size(), nil
}

func (b *uploadBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	b.h.Write(p[:n])
	b.n += int64(n)
	return n, err
}

func (b *uploadBody) Seek(offset int64, whence int) (int64, error) {
	pos, err := b.r.Seek(offset, whence)
	if err != nil {
		return pos, err
	}
	if pos != 0 {
		return pos, errors.New("upload body can only seek back to the start")
	}
	b.h.Reset()
	b.n = 0
	return 0, nil
}

func (b *uploadBody) Close() error { return b.f.Close() }

func (b *uploadBody) sum() string { return hex.EncodeToString(b.h.Sum(nil)) }

func (e *syncEngine) saveState() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.saveStateLocked()
}

func (e *syncEngine) saveStateLocked() {
	path, err := syncStatePath(e.accountID)
	if err != nil {
		return
	}
	data, err := json.MarshalIndent(e.state, "", "  ")
	if err != nil {
		return
	}
	_ = os.WriteFile(path, data, 0o600)
}

// addWatchesRecursive is a no-op when w is nil -- runSyncLoop passes nil here
// when it degraded to poll-only mode because no fsnotify watcher could be
// created (see newWatcherWithRetry).
func (e *syncEngine) addWatchesRecursive(w *fsnotify.Watcher) {
	if w == nil {
		return
	}
	_ = filepath.WalkDir(e.folder, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if path != e.folder && isIgnoredName(d.Name()) {
				return filepath.SkipDir
			}
			_ = w.Add(path)
		}
		return nil
	})
}

func (e *syncEngine) printSummary() {
	fmt.Printf("\n--- Sync summary ---\n")
	fmt.Printf("Downloaded: %d\n", e.downloaded.Load())
	fmt.Printf("Uploaded:   %d\n", e.uploaded.Load())
	fmt.Printf("Removed:    %d\n", e.deleted.Load())
	fmt.Printf("Moved:      %d\n", e.moved.Load())
}

// syncSetup captures the outcome of the interactive part of starting a sync:
// authentication, sync folder resolution, and (on a brand new setup) the
// choice of how to resolve pre-existing local/remote conflicts and which
// folders to sync. runAsDaemon computes it once in the foreground, before
// detaching, and hands it to the detached child so the child's first
// reconcile pass applies those decisions rather than prompting a second time.
type syncSetup struct {
	cfg          *Config
	sc           *storageClient
	folder       string
	rootID       string
	conflictMode string
	isFirstSetup bool
}

// onboardingChecklist prints a running numbered list of completed first-run
// setup steps as onboarding proceeds ("1. ✅ Logged in to account: acme",
// "2. ✅ Sync folder selected (~/Brick)", ...), so the user is left with a
// persistent summary of everything that was just configured. Safe to call
// methods on a nil pointer, so callers outside the first-run flow (e.g.
// --switch-accounts) can pass nil and skip the checklist entirely.
//
// Between entries, onboarding prints transient status text and prompts (e.g.
// "Opening browser for login...", the Y/n questions themselves) via print,
// println, printf and promptRow rather than fmt directly. Those calls track
// how many terminal rows that text used in pending; the next call to done
// erases exactly those rows before drawing the new entry, so the finished
// checklist ends up as one contiguous block instead of interleaved with the
// now-irrelevant prompts that produced each entry.
type onboardingChecklist struct {
	n       int
	pending int
}

// print writes s to stdout and, unless c is nil, counts the rows it used
// toward the next done call's erasure. Each line terminated by a '\n' counts
// for as many rows as it actually occupies on screen — a line longer than
// the terminal width wraps onto more than one row — so the eventual
// cursor-up in done lands back at the true start of the ephemeral block
// rather than undershooting on a long line like the OAuth URL.
func (c *onboardingChecklist) print(s string) {
	fmt.Print(s)
	if c == nil {
		return
	}
	width := 0
	if wd, _, err := term.GetSize(os.Stdout.Fd()); err == nil {
		width = wd
	}
	lines := strings.Split(s, "\n")
	for _, line := range lines[:len(lines)-1] {
		c.pending += rowsForLine(line, width)
	}
}

// rowsForLine returns how many terminal rows a single line (no embedded
// newlines) occupies once printed, given a terminal width (0 if unknown, in
// which case it's assumed not to wrap).
func rowsForLine(line string, width int) int {
	if width <= 0 {
		return 1
	}
	n := visibleWidth(line)
	if n == 0 {
		return 1
	}
	return (n + width - 1) / width
}

func (c *onboardingChecklist) printf(format string, args ...any) {
	c.print(fmt.Sprintf(format, args...))
}

func (c *onboardingChecklist) println(s string) {
	c.print(s + "\n")
}

// promptRow records one additional pending row for a prompt printed via
// print/printf without a trailing newline, whose row is nonetheless used up
// once the terminal echoes the user's answer and Enter.
func (c *onboardingChecklist) promptRow() {
	if c != nil {
		c.pending++
	}
}

// done erases the rows accumulated since the last entry (if any), then draws
// the next numbered checklist entry.
func (c *onboardingChecklist) done(format string, args ...any) {
	if c == nil {
		return
	}
	if c.pending > 0 {
		fmt.Printf("\033[%dA\033[J", c.pending)
		c.pending = 0
	}
	if c.n == 0 {
		fmt.Println()
	}
	c.n++
	fmt.Printf("%d. ✅ %s\n", c.n, fmt.Sprintf(format, args...))
}

// promptYesNo prints prompt (which may itself lead with "\n" for blank-line
// spacing) and reads a Y/n response from stdin, returning whether the user
// answered yes (the default for an empty or unreadable response). When
// checklist is non-nil, the prompt's row is tracked so a later checklist
// entry can erase it.
func promptYesNo(checklist *onboardingChecklist, prompt string) bool {
	checklist.print(prompt)
	checklist.promptRow()
	reader := bufio.NewReader(os.Stdin)
	response, err := reader.ReadString('\n')
	return err == nil && strings.TrimSpace(strings.ToLower(response)) != "n"
}

// displayPath renders an absolute path relative to the user's home directory
// (prefixed with ~) when it falls under it, or as the full path otherwise.
func displayPath(abs string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return abs
	}
	if abs == home {
		return "~"
	}
	if rel, relErr := filepath.Rel(home, abs); relErr == nil && !strings.HasPrefix(rel, "..") {
		return filepath.Join("~", rel)
	}
	return abs
}

// errUnreachable wraps a failure to reach the auth or Storage API while
// starting a sync. A start that leads into a long-running sync (the
// foreground sync and the daemon child) retries after it by itself, with
// backoff (see retryWhileUnreachable); one that is only a check fails fast.
var errUnreachable = errors.New("could not reach Brick")

// Backoff between start attempts while Brick is out of reach: 5s, doubling
// up to 5 minutes. Variables so tests can shorten them.
var (
	startRetryMin = 5 * time.Second
	startRetryMax = 5 * time.Minute
)

// retryWhileUnreachable runs fn until it returns anything but an
// errUnreachable error — no network yet after a wake, or brick started
// before the network was up — logging each failure and backing off between
// attempts. Interrupting the process is the way out, as for a running sync.
func retryWhileUnreachable(fn func() error) error {
	d := startRetryMin
	for {
		err := fn()
		if err == nil || !errors.Is(err, errUnreachable) {
			return err
		}
		log.Printf("%v; retrying in %s", err, d)
		time.Sleep(d)
		d = min(d*2, startRetryMax)
	}
}

// resolveSyncRoot resolves the account's root folder, the Storage API
// reachability check a sync starts with. A failure other than an expired
// session is marked errUnreachable.
func resolveSyncRoot(sc *storageClient, storageURL string) (*storageNode, error) {
	root, err := sc.resolveRoot(context.Background())
	if errors.Is(err, errSessionExpired) {
		return nil, fmt.Errorf("could not reach storage API at %s: %w", storageURL, err)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: storage API at %s: %w", errUnreachable, storageURL, err)
	}
	return root, nil
}

// prepareSync runs the interactive setup steps needed before a sync can
// start: authentication, sync folder resolution (prompting on first run), a
// Storage API reachability check, and (on a brand new setup) the sync-scope
// onboarding. With retry, the steps that need the network wait for it (see
// retryWhileUnreachable) instead of failing.
func prepareSync(apiURL, storageURL string, retry bool) (*syncSetup, error) {
	checklist := &onboardingChecklist{}
	attempt := func(fn func() error) error {
		if retry {
			return retryWhileUnreachable(fn)
		}
		return fn()
	}

	var cfg *Config
	err := attempt(func() (err error) {
		cfg, err = ensureAuthenticated(apiURL, checklist)
		return err
	})
	if err != nil {
		return nil, err
	}
	if cfg.ActiveAccountID == "" {
		return nil, errors.New("no active account selected; run 'brick switch-accounts' first")
	}

	ac := cfg.activeAccount()
	isFirstSetup := ac == nil || strings.TrimSpace(ac.StorageSyncFolder) == ""
	folder, conflictMode, err := ensureStorageSyncFolder(cfg, checklist)
	if err != nil {
		return nil, err
	}

	sc := &storageClient{baseURL: storageURL, apiURL: apiURL, accountID: cfg.ActiveAccountID, cfg: cfg}
	var root *storageNode
	err = attempt(func() (err error) {
		root, err = resolveSyncRoot(sc, storageURL)
		return err
	})
	if err != nil {
		return nil, err
	}

	if isFirstSetup {
		if err := runSyncScopeOnboarding(sc, root.ID, cfg, checklist); err != nil {
			return nil, err
		}
		if err := promptForRemoteControl(cfg, checklist); err != nil {
			return nil, err
		}
		checklist.done("Done and ready to go!")
		fmt.Println()
	}

	return &syncSetup{
		cfg:          cfg,
		sc:           sc,
		folder:       folder,
		rootID:       root.ID,
		conflictMode: conflictMode,
		isFirstSetup: isFirstSetup,
	}, nil
}

// runSyncCmd handles `brick sync [flags]` — the subcommand form of what used
// to be brick's default (bare) action. It owns a dedicated FlagSet so its
// -d/-r/-s never collide with the root command's own flags (which mean
// different things: -h/-v, etc.), and reproduces exactly the branching that
// used to live at the bottom of main(): selective-sync config, listing
// selective-sync, the detached-daemon-child re-exec check, daemon start, and
// finally the default foreground sync. None of that internal logic changed —
// only its container moved out of main().
func runSyncCmd(args []string, noUpgradeCheck bool) {
	syncFlags := flag.NewFlagSet("sync", flag.ExitOnError)
	var (
		daemon            bool
		daemonJSON        bool
		remoteControl     bool
		selectiveSync     bool
		listSelectiveSync bool
		dryRun            bool
	)
	syncFlags.BoolVar(&daemon, "d", false, "")
	syncFlags.BoolVar(&daemon, "daemon", false, "")
	// Undocumented: only used together with -d/--daemon, by the companion app
	// that starts brick in daemon mode. See README for the JSON output shapes.
	syncFlags.BoolVar(&daemonJSON, "json", false, "")
	syncFlags.BoolVar(&remoteControl, "r", false, "")
	syncFlags.BoolVar(&remoteControl, "remote-control", false, "")
	syncFlags.BoolVar(&selectiveSync, "s", false, "")
	syncFlags.BoolVar(&selectiveSync, "selective-sync", false, "")
	syncFlags.BoolVar(&listSelectiveSync, "list-selective-sync", false, "")
	syncFlags.BoolVar(&dryRun, "dry-run", false, "")
	syncFlags.Var(&agentRootsFlag, "agent-root", "")
	_ = syncFlags.Parse(args)

	// Skipped entirely under -d --json: checkForUpdates can print a prompt
	// and read stdin, which would break the "exactly one JSON line on
	// stdout" contract.
	upgradeChecksEnabled = !noUpgradeCheck && !isRunningInDevelopment()
	if upgradeChecksEnabled && !(daemon && daemonJSON) {
		checkForUpdates()
	}
	apiURL := resolveAPIURL()
	storageURL := resolveStorageAPIURL()

	// Detached daemon child: runAsDaemon re-execs the binary with this env var
	// set, handing over the folder/conflict-mode decisions made interactively
	// in the foreground parent so they're applied here without prompting again.
	if folder := os.Getenv(daemonFolderEnv); folder != "" {
		isFirstSetup := os.Getenv(daemonFirstSetupEnv) == "1"
		if err := runDaemonChild(apiURL, storageURL, remoteControl, folder, os.Getenv(daemonConflictModeEnv), isFirstSetup); err != nil {
			if errors.Is(err, errLoginDeclined) {
				return
			}
			log.Fatalf("Storage sync failed: %v", err)
		}
		return
	}

	// Selective sync: update which folders are excluded from sync.
	if selectiveSync {
		if err := runWithAutoRelogin(apiURL, switchAccountsReloginPrompt, func() error { return runSelectiveSync(apiURL, storageURL) }); err != nil {
			log.Fatalf("Selective sync failed: %v", err)
		}
		return
	}

	// List selective sync: print the folders currently excluded from sync.
	if listSelectiveSync {
		if err := runListSelectiveSync(); err != nil {
			log.Fatalf("List selective sync failed: %v", err)
		}
		return
	}

	// Dry run: report what a real sync would do right now, without
	// transferring, deleting or writing anything.
	if dryRun {
		if err := runWithAutoRelogin(apiURL, authFailedReloginPrompt, func() error {
			return runSyncDryRun(apiURL, storageURL)
		}); err != nil {
			if errors.Is(err, errLoginDeclined) {
				return
			}
			log.Fatalf("Dry run failed: %v", err)
		}
		return
	}

	if daemon {
		if daemonJSON {
			runAsDaemonJSON(apiURL, storageURL, remoteControl)
			return // unreachable: runAsDaemonJSON always exits the process itself
		}
		if err := runWithAutoRelogin(apiURL, authFailedReloginPrompt, func() error {
			return runAsDaemon(apiURL, storageURL, remoteControl)
		}); err != nil {
			if errors.Is(err, errLoginDeclined) {
				return
			}
			log.Fatalf("Failed to start daemon: %v", err)
		}
		return
	}

	if err := runWithAutoRelogin(apiURL, authFailedReloginPrompt, func() error {
		return runStorageSync(apiURL, storageURL, remoteControl)
	}); err != nil {
		if errors.Is(err, errLoginDeclined) {
			return
		}
		log.Fatalf("Storage sync failed: %v", err)
	}
}

// runStorageSync performs an initial full sync of storageSyncFolder with the
// Storage API, then watches the folder and polls the API for changes until
// interrupted. Creates, updates and deletes all push from whichever side made
// the change to the other; simultaneous edits of the same file are the one
// case where the API's copy wins.
func runStorageSync(apiURL, storageURL string, remoteControl bool) error {
	// Only one sync engine may run per user at a time — a second reconcileAll
	// loop against the same folder would race the first. Acquired before
	// anything else so a second invocation (e.g. the desktop app trying to
	// launch brick when it's already running) fails fast instead of corrupting
	// state. Released automatically by the OS if this process dies, so a
	// crash never leaves a stale lock behind.
	lockPath, err := instanceLockPath()
	if err != nil {
		return err
	}
	lock, err := acquireInstanceLock(lockPath)
	if err != nil {
		if errors.Is(err, errInstanceLocked) {
			return errors.New("brick is already running for this user")
		}
		return err
	}

	setup, err := prepareSync(apiURL, storageURL, true)
	if err != nil {
		lock.Release()
		return err
	}

	// The lock is released as soon as the loop stops, rather than deferred to
	// function exit, because the detach case below needs it free before
	// startDaemonProcess (via runAsDaemon) tries to acquire its own copy.
	detach, err := runSyncLoop(setup, remoteControl, false)
	lock.Release()
	if err != nil {
		return err
	}
	if detach {
		fmt.Println("Detaching sync into a background daemon...")
		return runAsDaemon(apiURL, storageURL, remoteControl)
	}
	return nil
}

// spinnerFrames animates runWithSpinnerVia — the standard Braille spinner
// used by many other CLIs, which reads as motion in effectively every
// terminal.
var spinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

// runWithSpinnerVia calls render every 80ms with label and the current
// spinner frame while fn runs, then once more with the finished result
// ("label done", or "label failed: <err>") once it returns — agnostic to
// where those actually get drawn, so the same animation loop can drive both a
// plain terminal (runWithSpinner, \r-redraw) and the interactive sync TUI's
// log pane (runWithSpinnerTUI, a replace-in-place scrollback line).
func runWithSpinnerVia(render func(text string, final bool), label string, fn func() error) error {
	stop := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(80 * time.Millisecond)
		defer ticker.Stop()
		i := 0
		render(fmt.Sprintf("%s %s", label, spinnerFrames[i]), false)
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				i = (i + 1) % len(spinnerFrames)
				render(fmt.Sprintf("%s %s", label, spinnerFrames[i]), false)
			}
		}
	}()

	err := fn()
	close(stop)
	<-stopped // wait for the goroutine's last frame before the final render, or the two would interleave

	if err != nil {
		render(fmt.Sprintf("%s failed: %v", label, err), true)
	} else {
		render(fmt.Sprintf("%s done", label), true)
	}
	return err
}

// runWithSpinner prints label with an animated spinner directly on stdout
// while fn runs — used by `sync --dry-run`, a plain one-shot command whose
// output carries no timestamps of its own, and has no TUI to route through.
// On a non-TTY stdout (piped/redirected/logged) it prints label as a single
// static line instead and skips the animation entirely, so the \r-driven
// redraw never corrupts non-interactive output.
func runWithSpinner(label string, fn func() error) error {
	if !term.IsTerminal(os.Stdout.Fd()) {
		fmt.Println(label)
		return fn()
	}
	return runWithSpinnerVia(func(text string, final bool) {
		fmt.Printf("\r\033[K%s", text)
		if final {
			fmt.Println()
		}
	}, label, fn)
}

// runWithSpinnerPlain is runWithSpinner with every line prefixed by the
// current timestamp and "CLI: " (captured once, not re-stamped per frame), matching the
// format every other line around it already carries via newTimestampWriter
// (see logtime.go) — used for the real sync's plain/non-interactive terminal
// output, as opposed to dry-run's own untimed runWithSpinner.
func runWithSpinnerPlain(label string, fn func() error) error {
	prefix := logLinePrefix()
	if !term.IsTerminal(os.Stdout.Fd()) {
		fmt.Println(prefix + label)
		return fn()
	}
	return runWithSpinnerVia(func(text string, final bool) {
		fmt.Printf("\r\033[K%s%s", prefix, text)
		if final {
			fmt.Println()
		}
	}, label, fn)
}

// runWithSpinnerTUI runs fn while animating label as a single line in the
// interactive sync TUI's log pane, replaced in place each frame (see
// spinnerLineMsg in tui.go) rather than pushed as a new scrollback line every
// tick. Sent directly to prog rather than through the log package, so unlike
// every other line in that pane, it is never mirrored into brick.log —
// prefixed with the timestamp and "CLI: " by hand instead (captured once, not re-stamped per frame) to
// match the format log.Printf lines around it get via newTimestampWriter.
func runWithSpinnerTUI(prog *tea.Program, label string, fn func() error) error {
	prefix := logLinePrefix()
	return runWithSpinnerVia(func(text string, final bool) {
		prog.Send(spinnerLineMsg{text: prefix + text, done: final})
	}, label, fn)
}

// runSyncDryRun reports what `brick sync` would do right now — every file
// that would be uploaded, downloaded, or otherwise changed — without
// transferring, deleting, or writing anything: no instance lock is taken, no
// blob moves in either direction, and the sync-state file is neither read for
// writing nor saved. It runs the exact same tree comparison and MD5
// verification the real sync uses (see verifyUnsyncedFileMatches), then
// classifies each file with dryRunClassify instead of acting on it.
func runSyncDryRun(apiURL, storageURL string) error {
	setup, err := prepareSync(apiURL, storageURL, false)
	if err != nil {
		return err
	}
	cfg, sc, folder := setup.cfg, setup.sc, setup.folder
	ac := cfg.ensureActiveAccount()

	eng := &syncEngine{
		sc:           sc,
		folder:       folder,
		accountID:    cfg.ActiveAccountID,
		rootID:       setup.rootID,
		excludeDirs:  ac.ExcludeDirs,
		firstSync:    setup.isFirstSetup,
		conflictMode: setup.conflictMode,
		state:        loadSyncState(cfg.ActiveAccountID, folder),
		kinds:        packageKindsFor(sc),
	}

	ctx := context.Background()

	var remoteFiles map[string]storageNode
	if err := runWithSpinner("Fetching folder tree from Brick...", func() error {
		eng.kinds.refreshIfStale(ctx)
		var remoteFolders map[string]storageNode
		var buildErr error
		remoteFiles, remoteFolders, _, buildErr = eng.buildRemoteTree(ctx)
		eng.remoteTreeIDToRel = buildRemoteIDIndex(remoteFiles, remoteFolders)
		return buildErr
	}); err != nil {
		return fmt.Errorf("could not read remote files: %w", err)
	}

	var localFiles map[string]int64
	// Same content-MD5 comparison the real sync would make, so a dry run
	// reports the same skip decisions it would actually make.
	var verifiedIdentical map[string]bool
	var migrationNotes []string
	if err := runWithSpinner("Comparing local files with folder tree...", func() error {
		var buildErr error
		localFiles, _, buildErr = eng.buildLocalTree()
		if buildErr != nil {
			return buildErr
		}
		migrationNotes, _ = eng.migratePackageFolders(remoteFiles, localFiles, true)
		verifiedIdentical = eng.verifyUnsyncedFileMatches(remoteFiles, localFiles)
		eng.planDryRunPointers(ctx, remoteFiles, localFiles)
		return nil
	}); err != nil {
		return fmt.Errorf("could not read local files: %w", err)
	}

	keys := map[string]struct{}{}
	for k := range remoteFiles {
		keys[k] = struct{}{}
	}
	for k := range localFiles {
		keys[k] = struct{}{}
	}
	for k := range eng.state.Entries {
		keys[k] = struct{}{}
	}
	rels := make([]string, 0, len(keys))
	for k := range keys {
		rels = append(rels, k)
	}
	sort.Strings(rels)

	// Exactly one blank row separates the spinners above from whatever comes
	// next, whether that's the file list or (count == 0) the "nothing to
	// sync" line — so no second blank row is printed between the list and
	// the closing summary either; the list has already left the cursor
	// after its last line.
	fmt.Println()
	count := 0
	for _, note := range migrationNotes {
		count++
		fmt.Println(note)
	}
	for _, rel := range rels {
		label, ok := dryRunClassify(eng, rel, remoteFiles, localFiles, verifiedIdentical)
		if !ok {
			continue
		}
		count++
		fmt.Println(rel)
		fmt.Printf("  - %s\n", label)
	}

	if count == 0 {
		fmt.Println("Nothing to sync — the local folder and the server already match.")
	} else {
		fmt.Println()
		fmt.Printf("%d file(s) would be synced.\n", count)
	}
	return nil
}

// runSetupAndExit runs the exact same preamble as a normal sync start —
// acquiring the instance lock, authenticating, resolving (and if needed,
// interactively onboarding) the sync folder, and confirming the Storage API
// is reachable — but stops just short of actually syncing anything or
// watching the folder. Meant for a companion app to drive brick's normal
// interactive setup once (e.g. during its own installer) and get a clear
// success/failure signal without leaving a sync running afterward.
func runSetupAndExit(apiURL, storageURL string) error {
	lockPath, err := instanceLockPath()
	if err != nil {
		return err
	}
	lock, err := acquireInstanceLock(lockPath)
	if err != nil {
		if errors.Is(err, errInstanceLocked) {
			return errors.New("brick is already running for this user")
		}
		return err
	}
	defer lock.Release()

	if _, err := prepareSync(apiURL, storageURL, false); err != nil {
		return err
	}

	fmt.Println("✅ Brick CLI is correctly configured and can reach the Brick API.")
	return nil
}

// newWatcherWithRetry tries a few times to create the fsnotify watcher,
// since a creation failure (typically EMFILE against the system's
// fs.inotify.max_user_instances ceiling) is often transient on a busy
// desktop — another process closing an inotify instance a moment later is
// common. Returns the last error only once every attempt has failed, letting
// the caller decide whether to degrade gracefully instead of treating a
// transient resource ceiling as fatal.
func newWatcherWithRetry() (*fsnotify.Watcher, error) {
	const attempts = 3
	const delay = 500 * time.Millisecond
	var lastErr error
	for i := 0; i < attempts; i++ {
		if i > 0 {
			time.Sleep(delay)
		}
		w, err := fsnotify.NewWatcher()
		if err == nil {
			return w, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

// runSyncLoop builds the sync engine from setup and runs it — the initial
// full reconciliation, then the filesystem watcher and periodic poll — until
// interrupted (Ctrl+C/SIGTERM in the foreground case; SIGTERM when stopping a
// detached daemon). background is true when this is the detached daemon
// child (as opposed to a foreground run), and is recorded in the control
// discovery file so a later 'brick switch-accounts' knows whether it's
// safe to relaunch a replacement daemon after stopping this one.
//
// The returned bool is true when the loop stopped because the user pressed
// 'D' to detach into a background daemon (only possible when background is
// false and stdin/stdout are a terminal); the caller is then responsible for
// actually starting that daemon, since this function has no daemon-mode
// knowledge of its own.
func runSyncLoop(setup *syncSetup, remoteControl, background bool) (detach bool, err error) {
	cfg, sc, folder := setup.cfg, setup.sc, setup.folder
	// cfg.RemoteControl, set during onboarding (see promptForRemoteControl),
	// makes remote control the default without needing -r on every run; -r
	// still forces it on for this invocation even if the config default is off.
	remoteControl = remoteControl || cfg.RemoteControl
	ac := cfg.ensureActiveAccount()

	eng := &syncEngine{
		sc:              sc,
		folder:          folder,
		accountID:       cfg.ActiveAccountID,
		rootID:          setup.rootID,
		excludeDirs:     ac.ExcludeDirs,
		firstSync:       setup.isFirstSetup,
		conflictMode:    setup.conflictMode,
		state:           loadSyncState(cfg.ActiveAccountID, folder),
		recentlyWritten: map[string]time.Time{},
		kinds:           packageKindsFor(sc),
	}
	eng.setState("starting")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigCh
		fmt.Println()
		cancel()
	}()

	// Coalesce reconcile requests from the watcher and the poll ticker.
	// Defined ahead of the interactive keyboard-shortcut setup below so 'P'
	// (pause/resume) can wake the debounce worker immediately on resume, the
	// same way /v1/resume does.
	trigger := make(chan struct{}, 1)
	notify := func() {
		select {
		case trigger <- struct{}{}:
		default:
		}
	}

	// Interactive mode (foreground run attached to a real terminal) gets the
	// full-screen sync TUI (see tui.go) with keyboard shortcuts (Ctrl+C, D to
	// detach, P to pause/resume, / to search). Anything else — the detached
	// daemon child, or output/input that isn't a terminal — keeps the plain
	// one-line banner and ordinary scrolling log output.
	interactive := !background && term.IsTerminal(os.Stdin.Fd()) && term.IsTerminal(os.Stdout.Fd())
	if !interactive {
		printSyncBanner(folder)
	}

	// Mirror everything logged during this sync into brick.log (see
	// synclog.go) alongside whatever's shown in the terminal, so a user or
	// support engineer can inspect recent sync activity after the fact.
	// Non-fatal if it can't be opened (e.g. a read-only home) — sync
	// proceeds with terminal-only logging.
	var syncLog *syncLogWriter
	if sl, slErr := newSyncLogWriter(); slErr != nil {
		log.Printf("could not open %s: %v", syncLogFileName, slErr)
	} else {
		syncLog = sl
		defer syncLog.Close()
	}
	baseLogOutput := io.Writer(os.Stderr)
	if syncLog != nil {
		baseLogOutput = io.MultiWriter(os.Stderr, syncLog)
	}
	baseLogOutput = newTimestampWriter(newPlainLogWriter(baseLogOutput))
	log.SetOutput(baseLogOutput)

	var detachRequested atomic.Bool
	var prog *tea.Program
	var cleanupOnce sync.Once
	cleanupInteractive := func() {
		cleanupOnce.Do(func() {
			if prog != nil {
				// Safe even if the program already quit on its own (e.g. the
				// user pressed Ctrl+C/D inside it) — Quit is a no-op once the
				// program has exited, and Wait then returns immediately.
				prog.Quit()
				prog.Wait()
			}
			if interactive {
				connStatus.setDisplay(nil)
				log.SetOutput(baseLogOutput)
				yamuxLogQuiet.Store(false)
			}
		})
	}
	defer cleanupInteractive()

	togglePause := func() {
		paused := !eng.paused.Load()
		eng.setPaused(paused)
		if !paused {
			notify() // wake the debounce worker immediately, as /v1/resume does
		}
	}

	// Remote file agent: register this device with the storage API. When
	// remoteControl is enabled, the allowed roots are also exposed so the same
	// user can browse/list/transfer files remotely; otherwise the storage API is
	// refused if it tries to call that functionality. Runs alongside sync;
	// failures here are non-fatal to syncing. Created ahead of the TUI, whose
	// Toggle R/W shortcut changes the agent's root; connected further down.
	agentRoots := resolveAgentRoots(cfg)
	agentSecret := newAgentSecret()
	settings := &syncExcludeDirsSettings{cfg: cfg, eng: eng, notify: notify}
	agent := startAgentServer(ctx, agentRoots, agentSecret, sc, remoteControl, cfg.TransferHistoryLimit, settings)

	if interactive {
		model := newSyncTUIModel(Version, folder, cancel, &detachRequested, togglePause)
		if upgradeChecksEnabled {
			model.setUpdateCheck(getRemoteVersion)
		}
		if remoteControl {
			model.setRemoteControl(agentRoots)
			model.setRCAccessToggle(rcAccessToggle(cfg, agent))
		}
		prog = tea.NewProgram(model, tea.WithAltScreen())
		eng.onQuota = func(q *storageQuota) { prog.Send(quotaMsg{q}) }
		tw := newTUILogWriter(prog)
		tuiOutput := io.Writer(tw)
		if syncLog != nil {
			tuiOutput = io.MultiWriter(tw, newPlainLogWriter(syncLog))
		}
		connStatus.setDisplay(tw.show)
		log.SetOutput(newTimestampWriter(tuiOutput))
		yamuxLogQuiet.Store(true)
		go func() {
			if _, runErr := prog.Run(); runErr != nil {
				// The TUI couldn't start (e.g. no usable terminal despite the
				// isatty checks above) or crashed — nothing more to render,
				// so unwind the loop the same way Ctrl+C would.
				cancel()
			}
		}()
	}

	// Storage quota for the banner's "Storage: ..." line,
	// refreshed here at startup and again below whenever a remote
	// change lands.
	eng.refreshQuotaAsync(ctx)

	agentConnected := make(chan struct{})
	go connectAgentWithReconnect(ctx, sc.baseURL, sc.apiURL, cfg, agentSecret, agent.handler(), remoteControl, agentConnected)
	defer deregisterAgent(sc.baseURL, sc.apiURL, cfg)
	if remoteControl {
		// Logged rather than printed: in interactive mode the sync TUI
		// owns the whole screen, and writing to stdout behind its back
		// would be clobbered by its next repaint.
		log.Printf("Remote control enabled (roots: %s)", formatAgentRoots(agentRoots))
	}
	// Give the agent connection a short head start so its own "Brick CLI
	// connected..." line reliably lands ahead of the initial reconcile
	// pass's own output below — purely for readable log ordering, capped
	// so a slow or unreachable connection never meaningfully delays sync
	// startup (it keeps retrying in the background regardless).
	select {
	case <-agentConnected:
	case <-time.After(2 * time.Second):
	case <-ctx.Done():
	}

	// Capture the server clock before the initial full reconcile so the first
	// incremental poll asks only for what changed after startup. Read before
	// (not after) the walk on purpose: anything that changes while the walk runs
	// still carries a timestamp at or after this cursor and so is caught by the
	// next poll rather than falling into a gap.
	bootstrapTime, btErr := eng.sc.serverNow(ctx)
	if btErr != nil && ctx.Err() == nil {
		logSyncErr(btErr, "could not read server time for incremental sync: %v", btErr)
	}

	// Wrap just this bootstrap pass's tree-fetch and local-compare steps with
	// a spinner — the same "Fetching folder tree from Brick..." / "Comparing
	// local files with folder tree..." rows `sync --dry-run` shows for the
	// same two steps, so a slow account doesn't look hung during what's
	// normally the slowest reconcile pass of the whole run. Rendered directly
	// into the TUI's log pane (interactive) or straight to stdout (plain
	// mode) rather than through the log package, so — unlike every actual
	// change reconcileAll goes on to log (uploads, downloads, ...) — neither
	// row is ever written to brick.log. Cleared right after so any later
	// debounce- or poll-triggered pass this sync's lifetime runs silently, as
	// those are normally fast enough that a spinner would just be noise.
	if interactive {
		eng.wrapFetchRemote = func(fn func() error) error {
			return runWithSpinnerTUI(prog, "Fetching folder tree from Brick...", fn)
		}
		eng.wrapCompareLocal = func(fn func() error) error {
			return runWithSpinnerTUI(prog, "Comparing local files with folder tree...", fn)
		}
	} else {
		eng.wrapFetchRemote = func(fn func() error) error {
			return runWithSpinnerPlain("Fetching folder tree from Brick...", fn)
		}
		eng.wrapCompareLocal = func(fn func() error) error {
			return runWithSpinnerPlain("Comparing local files with folder tree...", fn)
		}
	}

	// Initial full reconciliation (pulls everything, pushes local-only files).
	// If the user pauses partway through (see checkInterrupted), this returns
	// errPausedMidPass having synced only some files; eng.firstSync stays true
	// until a pass actually completes (set inside reconcileAll itself), and
	// resuming re-triggers the debounce worker below to pick up the rest.
	reconcileErr := eng.reconcileAll(ctx)
	eng.wrapFetchRemote = nil
	eng.wrapCompareLocal = nil
	if reconcileErr != nil {
		if errors.Is(reconcileErr, errSessionExpired) {
			return false, reconcileErr
		}
		if ctx.Err() == nil && !errors.Is(reconcileErr, errPausedMidPass) {
			logSyncErr(reconcileErr, "initial sync error: %v", reconcileErr)
		}
	} else {
		connStatus.ok(connSourceSync)
	}
	if bootstrapTime > 0 {
		eng.setCursor(bootstrapTime)
	}

	// watcher is nil when creation fails even after retrying (see
	// newWatcherWithRetry) -- typically EMFILE against the system's
	// fs.inotify.max_user_instances ceiling, which a busy desktop with many
	// terminals/editors/IDEs open can hit without brick's help. Rather than
	// treating that as fatal, every use of watcher below is guarded so the
	// sync loop runs in poll-only mode instead: local changes still reach the
	// server via the periodic forceReconcile backstop further down, just with
	// its ~30-minute cadence instead of the usual near-instant pickup.
	watcher, watcherErr := newWatcherWithRetry()
	if watcherErr != nil {
		log.Printf("⚠ could not create a filesystem watcher (%v) — falling back to polling only; local changes may take up to ~30 minutes to sync until this is resolved (see fs.inotify.max_user_instances)", watcherErr)
	} else {
		defer watcher.Close()
		eng.addWatchesRecursive(watcher)
	}

	// Debounced reconcile worker.
	go func() {
		var timer *time.Timer
		var timerC <-chan time.Time
		for {
			select {
			case <-ctx.Done():
				return
			case <-trigger:
				if timer == nil {
					timer = time.NewTimer(750 * time.Millisecond)
					timerC = timer.C
				} else {
					timer.Reset(750 * time.Millisecond)
				}
			case <-timerC:
				timer, timerC = nil, nil
				if eng.paused.Load() {
					// Gate only the reconcile call itself (not the watcher or
					// ticker) so resuming is instant: notify() below already
					// woke this worker, so resume just needs to flip the flag.
					continue
				}
				// changedPaths is the set of rel paths the watcher actually
				// reported since the last drain (see markLocalChange below) —
				// reconcileLocalChanges patches the cached local tree for just
				// those instead of a full walk of the sync folder. Empty when
				// this firing came from notify()'s other callers (e.g. the 'P'
				// resume shortcut) rather than a real filesystem event, in
				// which case reconcileLocalChanges behaves exactly like
				// reconcileAll.
				changedPaths := eng.drainLocalChanges()
				if err := eng.reconcileLocalChanges(ctx, changedPaths); err != nil {
					if errors.Is(err, errSessionExpired) {
						log.Printf("session expired — run 'brick login' to re-authenticate")
						cancel()
						return
					}
					if ctx.Err() == nil && !errors.Is(err, errPausedMidPass) {
						logSyncErr(err, "sync error: %v", err)
					}
				} else {
					connStatus.ok(connSourceSync)
					// Local changes (uploads/deletes) just landed remotely, so
					// the usage figures the banner reports are
					// now stale.
					eng.refreshQuotaAsync(ctx)
				}
				eng.addWatchesRecursive(watcher)
			}
		}
	}()

	// Periodic remote poll. Instead of walking every folder each tick, a single
	// /check-updates request asks whether anything the user can see changed
	// since the last poll; only then do we run a full reconcile. Every
	// fullReconcileEvery ticks we force a full reconcile regardless, as the
	// backstop for hard-deletes the incremental feed can't report (permanently
	// deleted / purged nodes leave no row to surface). Local changes still reach
	// reconcile immediately via the watcher + debounce worker above, untouched
	// by this.
	go func() {
		const fullReconcileEvery = 90 // 90 * 20s ≈ every 30 minutes
		t := time.NewTicker(20 * time.Second)
		defer t.Stop()
		ticks := 0
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if eng.paused.Load() {
					continue
				}
				ticks++

				var reconciled bool
				var pollErr error
				if ticks >= fullReconcileEvery {
					ticks = 0
					pollErr = eng.forceReconcile(ctx)
					reconciled = pollErr == nil
				} else {
					reconciled, pollErr = eng.pollRemoteChanges(ctx)
				}

				if pollErr != nil {
					if errors.Is(pollErr, errSessionExpired) {
						log.Printf("session expired — run 'brick login' to re-authenticate")
						cancel()
						return
					}
					if ctx.Err() == nil && !errors.Is(pollErr, errPausedMidPass) {
						logSyncErr(pollErr, "remote poll error: %v", pollErr)
					}
					continue
				}
				connStatus.ok(connSourceSync)
				if reconciled {
					eng.addWatchesRecursive(watcher)
					// Remote changes just landed locally, so the usage figures
					// the banner reports are now stale.
					eng.refreshQuotaAsync(ctx)
				}
			}
		}
	}()

	// Watcher event loop. Skipped entirely in poll-only mode (watcher == nil,
	// see newWatcherWithRetry) -- there is nothing to read events from, and
	// local changes are still picked up by the periodic forceReconcile
	// backstop above instead.
	if watcher != nil {
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case ev, ok := <-watcher.Events:
					if !ok {
						return
					}
					rel := filepath.ToSlash(mustRel(folder, ev.Name))
					if isIgnoredPath(rel) || eng.isOwnEcho(ev) {
						continue
					}
					eng.markLocalChange(rel)
					notify()
				case werr, ok := <-watcher.Errors:
					if !ok {
						return
					}
					log.Printf("watcher error: %v", werr)
				}
			}
		}()
	}

	<-ctx.Done()
	eng.saveState()
	// Tear down the TUI and restore log output before printing the summary
	// (or, on detach, before runStorageSync's "Detaching..." message), rather
	// than leaving it to the deferred call below: the alt screen (and raw
	// input mode) needs to be fully exited first, or the summary/detach
	// message would be drawn into a buffer nobody's showing.
	cleanupInteractive()
	if !detachRequested.Load() {
		eng.printSummary()
	}
	return detachRequested.Load(), nil
}

// ensureStorageSyncFolder returns the configured sync folder, prompting the user
// to set it if unset, expanding ~, creating it on disk, and persisting it.
// conflictMode is only meaningful the first time a folder is configured, and is
// empty otherwise; it reports how pre-existing local files that already have a
// remote counterpart should be reconciled during the very first sync.
func ensureStorageSyncFolder(cfg *Config, checklist *onboardingChecklist) (folder string, conflictMode string, err error) {
	ac := cfg.ensureActiveAccount()
	folder = strings.TrimSpace(ac.StorageSyncFolder)
	prompted := folder == ""
	if prompted {
		folder, conflictMode, err = promptForSyncFolder(checklist)
		if err != nil {
			return "", "", err
		}
	}

	if strings.HasPrefix(folder, "~") {
		if home, herr := os.UserHomeDir(); herr == nil {
			folder = filepath.Join(home, strings.TrimPrefix(folder, "~"))
		}
	}
	abs, err := filepath.Abs(folder)
	if err != nil {
		return "", "", err
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return "", "", fmt.Errorf("could not create sync folder: %w", err)
	}
	if ac.StorageSyncFolder != abs {
		ac.StorageSyncFolder = abs
		if err := saveConfig(cfg); err != nil {
			return "", "", err
		}
		if prompted {
			checklist.done("Sync folder selected (%s)", displayPath(abs))
		} else {
			fmt.Printf("Saved storageSyncFolder = %s\n", abs)
		}
	}
	return abs, conflictMode, nil
}

// cameraUploadsFolder is the top-level folder the sync-scope onboarding
// leaves out by default, since it tends to hold a lot of large files.
const cameraUploadsFolder = "Camera Uploads"

// runSyncScopeOnboarding runs the final onboarding step: if the Brick account
// has any top-level folders, it asks whether to sync everything, everything
// but Camera Uploads (the default), or only the folders the user picks to
// include, writing whatever is left out into the active account's
// ExcludeDirs.
//
// While the account has no Camera Uploads folder, it is left out whatever
// the answer, so it isn't synced by default once the first camera upload
// creates it; the question then drops its "all but Camera Uploads" choice
// and defaults to everything. With no folders at all there's nothing to ask,
// and leaving out Camera Uploads is all this does.
func runSyncScopeOnboarding(sc *storageClient, rootID string, cfg *Config, checklist *onboardingChecklist) error {
	topFolders, totalSize, err := sc.folderSummary(context.Background(), rootID)
	if err != nil {
		return err
	}
	hasCamera := slices.ContainsFunc(topFolders, func(f storageNode) bool { return f.Name == cameraUploadsFolder })
	if len(topFolders) == 0 {
		ac := cfg.ensureActiveAccount()
		if slices.Contains(ac.ExcludeDirs, cameraUploadsFolder) {
			return nil
		}
		ac.ExcludeDirs = append(ac.ExcludeDirs, cameraUploadsFolder)
		return saveConfig(cfg)
	}

	checklist.println("\nOne last decision to make:")
	checklist.println("")

	const (
		optAll          = "all"
		optAllButCamera = "allButCamera"
		optPick         = "pick"
	)
	// Pre-set so huh highlights this option when the form opens.
	choice := optAll
	options := []huh.Option[string]{huh.NewOption(fmt.Sprintf("Sync all folders from Brick (%s)", humanSize(totalSize)), optAll)}
	if hasCamera {
		choice = optAllButCamera
		options = append(options, huh.NewOption(fmt.Sprintf("Sync all folders except %q from Brick", cameraUploadsFolder), optAllButCamera))
	}
	options = append(options, huh.NewOption("Pick which folders to sync", optPick))
	if err := huh.NewForm(huh.NewGroup(
		huh.NewSelect[string]().
			Title("Sync scope").
			Options(options...).
			Value(&choice),
	)).Run(); err != nil {
		return err
	}

	var excludeDirs []string
	switch choice {
	case optAll:
	case optAllButCamera:
		// Excluded even if the folder doesn't exist yet, so it's still left
		// out once the first camera upload creates it.
		excludeDirs = []string{cameraUploadsFolder}
	case optPick:
		options := make([]huh.Option[string], len(topFolders))
		// Pre-populated before Options()/Value() are chained below, so huh
		// ticks every folder except Camera Uploads.
		var includeDirs []string
		for i, f := range topFolders {
			options[i] = huh.NewOption(f.Name, f.Name)
			if f.Name != cameraUploadsFolder {
				includeDirs = append(includeDirs, f.Name)
			}
		}
		if err := huh.NewForm(huh.NewGroup(
			huh.NewMultiSelect[string]().
				Title("Select the folders to INCLUDE in sync (type \"x\" to toggle)").
				Options(options...).
				Value(&includeDirs),
		)).Run(); err != nil {
			return err
		}
		for _, f := range topFolders {
			if !slices.Contains(includeDirs, f.Name) {
				excludeDirs = append(excludeDirs, f.Name)
			}
		}
	}

	picked := len(excludeDirs)
	if !hasCamera {
		excludeDirs = append(excludeDirs, cameraUploadsFolder)
	}

	cfg.ensureActiveAccount().ExcludeDirs = excludeDirs
	if err := saveConfig(cfg); err != nil {
		return err
	}
	switch {
	case choice == optAllButCamera:
		checklist.done("Folders selected (all except %s)", cameraUploadsFolder)
	case picked == 0:
		checklist.done("Folders selected (all)")
	default:
		checklist.done("Folders selected (%d of %d)", len(topFolders)-picked, len(topFolders))
	}
	return nil
}

// runSelectiveSync lets the user update which top-level folders are synced,
// like the onboarding's "Pick which folders to sync": every folder not
// already excluded starts out ticked, and whatever ends up unticked is
// excluded. Folders newly excluded by this run are deleted from local disk
// immediately (they're no longer supposed to live on this device) and the
// updated exclude list is persisted to the active account's config.
//
// It refuses while another instance is running. That instance still has the
// old exclude list in memory, so a reconcile pass racing the deletions below
// would read them as real local deletes and soft-delete the folders on the
// Storage API — data loss, not just a stale view.
func runSelectiveSync(apiURL, storageURL string) error {
	if err := requireNoRunningInstance("brick sync -s"); err != nil {
		return err
	}

	cfg, err := ensureAuthenticated(apiURL, nil)
	if err != nil {
		return err
	}
	if cfg.ActiveAccountID == "" {
		return errors.New("no active account selected; run 'brick switch-accounts' first")
	}
	ac := cfg.ensureActiveAccount()
	folder := strings.TrimSpace(ac.StorageSyncFolder)
	if folder == "" {
		return errors.New("no sync folder configured yet; run 'brick sync' first to set one up")
	}

	sc := &storageClient{baseURL: storageURL, apiURL: apiURL, accountID: cfg.ActiveAccountID, cfg: cfg}
	root, err := sc.resolveRoot(context.Background())
	if err != nil {
		return fmt.Errorf("could not reach storage API at %s: %w", storageURL, err)
	}
	topFolders, _, err := sc.folderSummary(context.Background(), root.ID)
	if err != nil {
		return err
	}
	if len(topFolders) == 0 {
		fmt.Println("No folders to choose from — this account has no top-level folders yet.")
		return nil
	}

	names := make([]string, len(topFolders))
	options := make([]huh.Option[string], len(topFolders))
	for i, f := range topFolders {
		names[i] = f.Name
		options[i] = huh.NewOption(f.Name, f.Name)
	}
	// Pre-populated before Options()/Value() are chained below, so huh ticks
	// every folder not already excluded.
	prev := normalizeExcludeDirEntries(ac.ExcludeDirs)
	var includeDirs []string
	for _, name := range names {
		if !slices.Contains(prev, name) {
			includeDirs = append(includeDirs, name)
		}
	}
	if err := huh.NewForm(huh.NewGroup(
		huh.NewMultiSelect[string]().
			Title("Select the folders to INCLUDE in sync (type \"x\" to toggle)").
			Options(options...).
			Value(&includeDirs),
	)).Run(); err != nil {
		return err
	}

	excludeDirs, newlyExcluded := selectiveSyncExcludes(prev, names, includeDirs)

	// Safe to delete without pausing anything: requireNoRunningInstance above
	// established that no engine is reconciling this folder.
	for _, name := range newlyExcluded {
		abs := filepath.Join(folder, filepath.FromSlash(name))
		if err := os.RemoveAll(abs); err != nil {
			fmt.Printf("\033[31mCould not remove %s: %v\033[0m\n", abs, err)
			continue
		}
		fmt.Printf("Removed local copy of %s\n", name)
	}

	ac.ExcludeDirs = excludeDirs
	if err := saveConfig(cfg); err != nil {
		return err
	}
	fmt.Println("Saved selective sync settings.")
	fmt.Println("\nRun 'brick sync' to start syncing with the new selection.")
	return nil
}

// selectiveSyncExcludes works out the new exclude list after the user ticked
// include among the listed top-level folders, and which of those it newly
// excludes. Only the listed folders' entries change: any other entry in prev
// (a folder not on Brick yet, such as the Camera Uploads onboarding leaves
// out by default, a nested path added by hand, or a folder currently missing
// on the server) is kept, since the user was never shown it to untick.
func selectiveSyncExcludes(prev, listed, include []string) (exclude, newlyExcluded []string) {
	for _, d := range prev {
		if !slices.Contains(listed, d) || !slices.Contains(include, d) {
			exclude = append(exclude, d)
		}
	}
	for _, name := range listed {
		if !slices.Contains(include, name) && !slices.Contains(prev, name) {
			exclude = append(exclude, name)
			newlyExcluded = append(newlyExcluded, name)
		}
	}
	return exclude, newlyExcluded
}

// normalizeExcludeDirEntries trims the slashes isExcludedPath ignores anyway
// ("/Music/" excludes the same folder as "Music"), so an entry written by
// hand still matches the folder name it is compared with, and drops empty
// entries.
func normalizeExcludeDirEntries(dirs []string) []string {
	var out []string
	for _, d := range dirs {
		if d = strings.Trim(filepath.ToSlash(d), "/"); d != "" && !slices.Contains(out, d) {
			out = append(out, d)
		}
	}
	return out
}

// runListSelectiveSync prints the folders currently excluded from sync for
// the active account.
func runListSelectiveSync() error {
	cfg, err := loadOrCreateConfig()
	if err != nil {
		return err
	}
	if cfg.ActiveAccountID == "" {
		return errors.New("no active account selected; run 'brick switch-accounts' first")
	}
	ac := cfg.activeAccount()
	if ac == nil || len(ac.ExcludeDirs) == 0 {
		fmt.Println("No folders are excluded from sync.")
		return nil
	}
	fmt.Println("Folders excluded from sync:")
	for _, d := range ac.ExcludeDirs {
		fmt.Printf("  %s\n", d)
	}
	return nil
}

// escSubmitsInput returns a huh keymap identical to the default except the
// Input field's own Next binding (which already triggers a normal, gracefully
// self-erasing form completion) also fires on Esc, alongside Enter/Tab.
// huh.Input has no native "cancel" key of its own to repurpose, unlike
// huh.FilePicker's Esc-bound Close (see promptForSyncFolder), so this is what
// gives Esc something to do here at all. Pairs with promptCreateFolder
// treating an empty result as "user backed out" rather than as a real answer.
func escSubmitsInput() *huh.KeyMap {
	km := huh.NewDefaultKeyMap()
	km.Input.Next = key.NewBinding(key.WithKeys("enter", "tab", "esc"))
	return km
}

// filePickerFormHeight is passed to huh.FilePicker.Height on the onboarding
// folder pickers so they list 7 entries before scrolling, instead of huh's
// default of 3. It accounts for the field's title line and its own help line
// (see huh's FilePicker.WithHeight), which are subtracted from this value.
const filePickerFormHeight = 9

// filePickerHelpKeyMap returns a huh keymap identical to the default except
// the file picker's Open binding is labeled "→ open" in the help bar instead
// of huh's default "enter open". The bound keys are unchanged (l, right, and
// enter all still open a highlighted directory) — only the label shown is
// different, because on these two DirAllowed-only pickers, opening a
// directory with enter also immediately selects it as the field's value
// (bubbles/filepicker treats enter as both Open and Select), so "enter open"
// sitting right next to "enter submit" understates that opening via enter
// also finishes the picker. → only opens, so it's the accurate hint for
// browsing without committing.
func filePickerHelpKeyMap() *huh.KeyMap {
	km := huh.NewDefaultKeyMap()
	km.FilePicker.Open = key.NewBinding(
		key.WithKeys("l", "right", "enter"),
		key.WithHelp("→", "open"),
	)
	return km
}

// promptForSyncFolder interactively asks the user to pick a sync folder — the
// default ~/Brick or a custom folder browsed via a huh file picker — and, if
// that folder already contains files, how to resolve conflicts with the
// remote copy during the first sync. Esc while picking or creating a folder
// backs out to this top-level choice rather than continuing with a bogus
// (empty) folder.
func promptForSyncFolder(checklist *onboardingChecklist) (folder string, conflictMode string, err error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", "", fmt.Errorf("could not determine home directory: %w", err)
	}
	defaultFolder := filepath.Join(home, "Brick")

	checklist.println("\nYou have no sync folder configured (storageSyncFolder).")
	checklist.println("")

	const (
		optDefault = "default"
		optPick    = "pick"
		optCreate  = "create"
	)

	for {
		var choice string
		if err := huh.NewForm(huh.NewGroup(
			huh.NewSelect[string]().
				Title("Choose a sync folder").
				Options(
					huh.NewOption(fmt.Sprintf("Use %s", defaultFolder), optDefault),
					huh.NewOption(fmt.Sprintf("Pick existing folder in %s", home), optPick),
					huh.NewOption("Create folder", optCreate),
				).
				Value(&choice),
		)).Run(); err != nil {
			return "", "", err
		}

		switch choice {
		case optDefault:
			folder = defaultFolder
		case optPick:
			var picked string
			if err := huh.NewForm(huh.NewGroup(
				huh.NewFilePicker().
					Title("Pick a folder to sync").
					CurrentDirectory(home).
					DirAllowed(true).
					FileAllowed(false).
					Picking(true).
					Height(filePickerFormHeight).
					Value(&picked),
			)).WithKeyMap(filePickerHelpKeyMap()).Run(); err != nil {
				return "", "", err
			}
			if picked == "" {
				continue // Esc: back to "Choose a sync folder"
			}
			folder = picked
		case optCreate:
			created, err := promptCreateFolder(home)
			if err != nil {
				return "", "", err
			}
			if created == "" {
				continue // Esc: back to "Choose a sync folder"
			}
			folder = created
		}
		break
	}

	abs, err := filepath.Abs(folder)
	if err != nil {
		return "", "", err
	}
	hasFiles, err := dirHasEntries(abs)
	if err != nil {
		return "", "", err
	}
	if hasFiles {
		conflictMode, err = promptConflictMode(checklist)
		if err != nil {
			return "", "", err
		}
	}
	return abs, conflictMode, nil
}

// promptCreateFolder asks for a folder name (or relative path, e.g.
// "folder1/folder2") to create under home, creates it (and any missing
// parents) via MkdirAll, and returns its absolute path. Esc (see
// escSubmitsInput) submits with whatever's typed so far; an empty result
// means the user backed out, which the caller treats the same as backing out
// of the folder picker. It's not an error for the folder to already exist;
// MkdirAll never overwrites or removes existing content.
func promptCreateFolder(home string) (string, error) {
	var input string
	if err := huh.NewForm(huh.NewGroup(
		huh.NewInput().
			Title(fmt.Sprintf("Create folder in %s", home)).
			Value(&input),
	)).WithKeyMap(escSubmitsInput()).Run(); err != nil {
		return "", err
	}
	if strings.TrimSpace(input) == "" {
		return "", nil
	}

	folder := filepath.Join(home, input)
	if err := os.MkdirAll(folder, 0o755); err != nil {
		return "", fmt.Errorf("could not create folder %s: %w", folder, err)
	}
	return folder, nil
}

// syncExcludeDirsSettings is the agent's view of the active account's
// excludeDirs during a sync session: a change is saved to config.yaml, then
// handed to the engine and a reconcile pass triggered.
type syncExcludeDirsSettings struct {
	cfg    *Config
	eng    *syncEngine
	notify func()
}

// excludeDirs and setExcludeDirs hold tokenMu while touching cfg: it's what
// serializes rotateAccessToken's own saveConfig of the same *Config.
func (s *syncExcludeDirsSettings) excludeDirs() []string {
	tokenMu.Lock()
	defer tokenMu.Unlock()
	if ac := s.cfg.activeAccount(); ac != nil {
		return slices.Clone(ac.ExcludeDirs)
	}
	return nil
}

func (s *syncExcludeDirsSettings) setExcludeDirs(dirs []string) error {
	tokenMu.Lock()
	ac := s.cfg.ensureActiveAccount()
	prev := ac.ExcludeDirs
	ac.ExcludeDirs = dirs
	err := saveConfig(s.cfg)
	if err != nil {
		ac.ExcludeDirs = prev
	}
	tokenMu.Unlock()
	if err != nil {
		return err
	}

	s.eng.queueExcludeDirs(dirs)
	s.notify()
	if len(dirs) == 0 {
		log.Printf("Excluded folders updated remotely: none")
	} else {
		log.Printf("Excluded folders updated remotely: %s", strings.Join(dirs, ", "))
	}
	return nil
}

// promptForRemoteControl asks, during first-time onboarding, whether to
// enable remote file access (-r/--remote-control) by default and, if so,
// which folder to expose as its root and at what access level (read-only by
// default, or read/write). The choice is persisted to
// cfg.RemoteControl/cfg.AgentRoots so it takes effect on every future run
// without needing -r; declining here just means -r can still be used to
// force it on for a single invocation later.
func promptForRemoteControl(cfg *Config, checklist *onboardingChecklist) error {
	if !promptYesNo(checklist, "\nDo you want to remotely access files on this device via Brick? (Y/n): ") {
		return nil
	}
	checklist.println("")

	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("could not determine home directory: %w", err)
	}

	const (
		optHome   = "home"
		optCustom = "custom"
	)
	var root string
	for {
		choice := optHome
		if err := huh.NewForm(huh.NewGroup(
			huh.NewSelect[string]().
				Title("Which folder should be accessible remotely?").
				Options(
					huh.NewOption(fmt.Sprintf("Home folder (%s)", home), optHome),
					huh.NewOption("Custom folder", optCustom),
				).
				Value(&choice),
		)).Run(); err != nil {
			return err
		}

		root = home
		if choice == optCustom {
			var picked string
			if err := huh.NewForm(huh.NewGroup(
				huh.NewFilePicker().
					Title("Pick a folder to expose remotely").
					CurrentDirectory("/").
					DirAllowed(true).
					FileAllowed(false).
					Picking(true).
					Height(filePickerFormHeight).
					Value(&picked),
			)).WithKeyMap(filePickerHelpKeyMap()).Run(); err != nil {
				return err
			}
			if picked == "" {
				continue // Esc: back to "Which folder should be accessible remotely?"
			}
			root = picked
		}
		break
	}

	abs, err := filepath.Abs(root)
	if err != nil {
		return err
	}

	const (
		optReadOnly  = "readOnly"
		optReadWrite = "readWrite"
	)
	access := optReadOnly
	if err := huh.NewForm(huh.NewGroup(
		huh.NewSelect[string]().
			Title("Access level via remote control:").
			Options(
				huh.NewOption("Read-Only (read and upload files)", optReadOnly),
				huh.NewOption("Read/Write (read, upload, download, modify and delete files)", optReadWrite),
			).
			Value(&access),
	)).Run(); err != nil {
		return err
	}
	// Read-only stays unset so the entry is saved in the plain-path form.
	var readOnly *bool
	if access == optReadWrite {
		readOnly = new(bool)
	}

	cfg.RemoteControl = true
	present := false
	for i, r := range cfg.AgentRoots {
		if r.Path == abs {
			cfg.AgentRoots[i].ReadOnly = readOnly
			present = true
			break
		}
	}
	if !present {
		cfg.AgentRoots = append(cfg.AgentRoots, AgentRoot{Path: abs, ReadOnly: readOnly})
	}
	if err := saveConfig(cfg); err != nil {
		return err
	}

	level := "read-only"
	if access == optReadWrite {
		level = "read/write"
	}
	checklist.done("Remote file access enabled (root folder: %s, %s)", displayPath(abs), level)
	return nil
}

// promptConflictMode asks how to resolve files that already exist both
// locally (in a pre-existing, non-empty sync folder) and remotely, before any
// sync history exists for them.
func promptConflictMode(checklist *onboardingChecklist) (string, error) {
	checklist.println("The picked folder contains files. How should possible conflicts be handled on first sync?")
	checklist.println("")
	var mode string
	err := huh.NewForm(huh.NewGroup(
		huh.NewSelect[string]().
			Title("Conflict resolution").
			Options(
				huh.NewOption("Overwrite any duplicate files on this device.", "device"),
				huh.NewOption("Overwrite any duplicate files on Brick.", "brick"),
				huh.NewOption("Make a copy of any duplicate files (so nothing is lost).", "copy"),
			).
			Value(&mode),
	)).Run()
	return mode, err
}

// dirHasEntries reports whether path exists and contains at least one entry.
func dirHasEntries(path string) (bool, error) {
	entries, err := os.ReadDir(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	return len(entries) > 0, nil
}

// humanSize renders bytes as a human-readable size (e.g. "12.3 GB").
func humanSize(bytes int64) string {
	const unit = 1024
	if bytes < unit {
		return fmt.Sprintf("%d B", bytes)
	}
	div, exp := int64(unit), 0
	for n := bytes / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(bytes)/float64(div), "KMGTPE"[exp])
}

// --- small helpers ---

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// hashFileMD5 returns the whole-file MD5 of path, hex-encoded, in the same
// form the server stores as a node's contentMd5 (see brick-api's
// FileService.writeVersion) — compared directly against storageNode.ContentMD5
// by verifyUnsyncedFileMatches. Distinct from hashFile's sha256, which is
// purely local bookkeeping and never sent to the server.
func hashFileMD5(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := md5.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func mustRel(base, target string) string {
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return target
	}
	return rel
}

func parentOf(rel string) string {
	if i := strings.LastIndex(rel, "/"); i >= 0 {
		return rel[:i]
	}
	return ""
}

func baseName(rel string) string {
	if i := strings.LastIndex(rel, "/"); i >= 0 {
		return rel[i+1:]
	}
	return rel
}
