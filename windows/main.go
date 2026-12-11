// Karabas Go core update mirror for Windows.
//
// A single executable, no Python and no external DLLs. It mirrors what the
// official update server serves at:
//
//	http://dl.karabas.uk/dl/cores/index.txt
//	http://dl.karabas.uk/dl/cores/<file>.kg
//	http://dl.karabas.uk/dl/cores/<file>.kgfw
//
// Files are stored in the "dl" directory next to the exe (or -data-dir), the
// log goes to mirror.log next to the exe (or -log-file). The HTTP layout is
// identical to the Python version:
//
//	GET /dl/cores/index.txt
//	GET /dl/cores/<file>.kg?v=<first 8 hex of sha256>
//	GET /dl/cores/<file>.kgfw?v=<first 8 hex of sha256>
//	Range: bytes=N-  -> 206
package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	version          = "1.1-win"
	indexName        = "index.txt"
	manifestName     = "manifest.json"
	stateName        = "state.json"
	visitorName      = "visitors.json"
	visitorVersion   = 1
	lockName         = ".sync.lock"
	defaultPort      = 8095
	defaultUpstreams = "http://dl.karabas.uk/dl/cores/,http://karabas.uk/dl/cores/"
	maxIndexBytes    = 1 << 20
	logRotateBytes   = 10 << 20
)

type Config struct {
	DataDir       string
	Bind          string
	Port          int
	SyncEvery     time.Duration
	Source        string
	Upstreams     []string
	Repo          string
	Branch        string
	GitHubToken   string
	Timeout       time.Duration
	Retries       int
	Verify        bool
	Force         bool
	NoInitialSync bool
	SyncOnly      bool
	LogFile       string
}

type MirrorFile struct {
	Name   string
	Size   int64
	SHA256 string
	Kind   string // core or fwimage
}

// RemoteFile is one blob of the karabas-go GitHub repository.
type RemoteFile struct {
	Name   string
	Path   string // cores/name.kg or firmware/name.kgfw
	Size   int64
	GitSHA string // Git blob SHA-1 from the tree API
	URL    string
	SHA256 string // filled after the local file is hashed
	Kind   string
}

type Stats struct {
	Files      int
	Downloaded int
	Skipped    int
	Bytes      int64
	IndexSize  int
	IndexSHA   string
	Upstream   string
}

func (s Stats) Summary() string {
	return fmt.Sprintf("%d files, %d downloaded (%d bytes), %d already current, index %d bytes",
		s.Files, s.Downloaded, s.Bytes, s.Skipped, s.IndexSize)
}

type ManifestFile struct {
	Size    int64  `json:"size"`
	SHA256  string `json:"sha256"`
	GitSHA  string `json:"git_sha,omitempty"`
	MtimeNs int64  `json:"mtime_ns"`
}

type Manifest struct {
	Version int                     `json:"version"`
	Files   map[string]ManifestFile `json:"files"`
}

type State struct {
	LastSync    string `json:"last_sync"`
	IndexSize   int    `json:"index_size"`
	IndexSHA256 string `json:"index_sha256"`
	Files       int    `json:"files"`
	Downloaded  int    `json:"downloaded"`
	Skipped     int    `json:"skipped"`
	Bytes       int64  `json:"bytes"`
	Upstream    string `json:"upstream"`
	Version     string `json:"version"`
}

func main() {
	exeDir := "."
	if exe, err := os.Executable(); err == nil {
		exeDir = filepath.Dir(exe)
	}

	var cfg Config
	var upstreams string
	var showVersion bool
	token := os.Getenv("GITHUB_TOKEN")
	if token == "" {
		token = os.Getenv("GH_TOKEN")
	}
	flag.StringVar(&cfg.DataDir, "data-dir", filepath.Join(exeDir, "dl"), "where the cores are stored (default: dl next to the exe)")
	flag.StringVar(&cfg.LogFile, "log-file", filepath.Join(exeDir, "mirror.log"), "log file, empty for console only")
	flag.StringVar(&cfg.Bind, "bind", "0.0.0.0", "listen address")
	flag.IntVar(&cfg.Port, "port", defaultPort, "listen port")
	flag.DurationVar(&cfg.SyncEvery, "sync-every", 10*time.Minute, "sync interval, 0 disables periodic sync")
	flag.StringVar(&cfg.Source, "source", "github", "github (karabas-go) or mirror (dl.karabas.uk)")
	flag.StringVar(&cfg.Repo, "repo", "andykarpov/karabas-go", "GitHub repository for -source github")
	flag.StringVar(&cfg.Branch, "branch", "master", "GitHub branch for -source github")
	flag.StringVar(&cfg.GitHubToken, "github-token", token, "GitHub token for the tree API (optional)")
	flag.StringVar(&upstreams, "upstream", defaultUpstreams, "comma separated /dl/cores/ bases for -source mirror")
	flag.DurationVar(&cfg.Timeout, "timeout", 10*time.Minute, "timeout of one HTTP request/file")
	flag.IntVar(&cfg.Retries, "retries", 3, "download attempts per file")
	flag.BoolVar(&cfg.Verify, "verify", false, "re-hash every local file instead of trusting manifest.json")
	flag.BoolVar(&cfg.Force, "force", false, "re-download every file, even when the local copy is current")
	flag.BoolVar(&cfg.NoInitialSync, "no-initial-sync", false, "do not sync at startup")
	flag.BoolVar(&cfg.SyncOnly, "sync", false, "sync once and exit")
	flag.BoolVar(&showVersion, "version", false, "print version and exit")
	flag.Parse()

	if showVersion {
		fmt.Println(version)
		return
	}
	cfg.Source = strings.ToLower(strings.TrimSpace(cfg.Source))
	if cfg.Source != "github" && cfg.Source != "mirror" {
		fmt.Fprintln(os.Stderr, "invalid -source, use github or mirror")
		os.Exit(2)
	}
	if cfg.Repo == "" || cfg.Branch == "" {
		fmt.Fprintln(os.Stderr, "empty -repo or -branch")
		os.Exit(2)
	}
	if cfg.Port < 1 || cfg.Port > 65535 {
		fmt.Fprintln(os.Stderr, "invalid port")
		os.Exit(2)
	}
	if cfg.Timeout <= 0 {
		fmt.Fprintln(os.Stderr, "invalid timeout")
		os.Exit(2)
	}
	if cfg.Retries < 1 {
		cfg.Retries = 1
	}
	for _, u := range strings.Split(upstreams, ",") {
		u = strings.TrimSpace(u)
		if u == "" {
			continue
		}
		if !strings.HasSuffix(u, "/") {
			u += "/"
		}
		cfg.Upstreams = append(cfg.Upstreams, u)
	}
	if len(cfg.Upstreams) == 0 {
		cfg.Upstreams = []string{"http://dl.karabas.uk/dl/cores/"}
	}
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "cannot create %s: %v\n", cfg.DataDir, err)
		os.Exit(1)
	}

	logger, closeLog := newLogger(cfg.LogFile)
	defer closeLog()
	logger.Printf("karabas-mirror %s, data %s", version, cfg.DataDir)
	visitors := newVisitors(cfg.DataDir, logger)
	logger.Printf("unique visitors: %d", visitors.Unique())

	client := newHTTPClient(cfg.Timeout)
	syncer := &Syncer{cfg: &cfg, client: client, logger: logger}

	if cfg.SyncOnly {
		if _, err := syncer.Sync(); err != nil {
			logger.Printf("sync failed: %v", err)
			os.Exit(1)
		}
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if !cfg.NoInitialSync || cfg.SyncEvery > 0 {
		go syncLoop(ctx, syncer)
	}

	handler := &Server{cfg: &cfg, logger: logger, visitors: visitors}
	httpServer := &http.Server{
		Addr:              net.JoinHostPort(cfg.Bind, strconv.Itoa(cfg.Port)),
		Handler:           &loggingHandler{next: handler, logger: logger, visitors: visitors},
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20,
		ErrorLog:          logger,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Printf("serving http://%s/dl/cores/", httpServer.Addr)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	select {
	case <-sig:
		logger.Printf("stopping")
	case err := <-errCh:
		logger.Printf("server: %v", err)
		cancel()
		return
	}
	cancel()
	shutdown, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	_ = httpServer.Shutdown(shutdown)
}

func newLogger(path string) (*log.Logger, func()) {
	if path == "" {
		return log.New(os.Stdout, "", log.LstdFlags), func() {}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil && filepath.Dir(path) != "." {
		fmt.Fprintf(os.Stderr, "cannot create log directory: %v\n", err)
		os.Exit(1)
	}
	if st, err := os.Stat(path); err == nil && st.Size() > logRotateBytes {
		_ = os.Remove(path + ".1")
		_ = os.Rename(path, path+".1")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		fmt.Fprintf(os.Stderr, "cannot open %s: %v\n", path, err)
		os.Exit(1)
	}
	return log.New(io.MultiWriter(f, os.Stdout), "", log.LstdFlags), func() { _ = f.Close() }
}

func newHTTPClient(timeout time.Duration) *http.Client {
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DisableCompression:    true,
		MaxIdleConns:          4,
		IdleConnTimeout:       30 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		DialContext: (&net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
	}
	return &http.Client{Timeout: timeout, Transport: transport}
}

// ---- index ----

func safeName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	if name != strings.TrimSpace(name) || strings.HasPrefix(name, ".") {
		return false
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f || strings.ContainsRune(`/\:*?"<>|`, r) {
			return false
		}
	}
	lower := strings.ToLower(name)
	return strings.HasSuffix(lower, ".kg") || strings.HasSuffix(lower, ".kgfw")
}

func parseIndex(data []byte) ([]MirrorFile, map[string]MirrorFile, error) {
	var files []MirrorFile
	seen := make(map[string]MirrorFile)
	for lineno, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, "\t")
		var name, sizeText, sha, kind string
		switch fields[0] {
		case "firmware":
			continue
		case "core":
			if len(fields) < 8 {
				return nil, nil, fmt.Errorf("index line %d: short core line", lineno+1)
			}
			name, sizeText, sha, kind = fields[1], fields[5], fields[6], "core"
		case "fwimage":
			if len(fields) < 6 {
				return nil, nil, fmt.Errorf("index line %d: short fwimage line", lineno+1)
			}
			name, sizeText, sha, kind = fields[1], fields[4], fields[5], "fwimage"
		default:
			return nil, nil, fmt.Errorf("index line %d: unknown kind %q", lineno+1, fields[0])
		}
		if !safeName(name) {
			return nil, nil, fmt.Errorf("index line %d: unsafe file name %q", lineno+1, name)
		}
		size, err := strconv.ParseInt(sizeText, 10, 64)
		if err != nil || size <= 0 {
			return nil, nil, fmt.Errorf("index line %d: bad size %q", lineno+1, sizeText)
		}
		if len(sha) != 64 {
			return nil, nil, fmt.Errorf("index line %d: bad sha256", lineno+1)
		}
		if _, err := hex.DecodeString(sha); err != nil {
			return nil, nil, fmt.Errorf("index line %d: bad sha256", lineno+1)
		}
		item := MirrorFile{Name: name, Size: size, SHA256: strings.ToLower(sha), Kind: kind}
		if old, ok := seen[name]; ok && (old.Size != item.Size || old.SHA256 != item.SHA256) {
			return nil, nil, fmt.Errorf("index line %d: %s has two versions", lineno+1, name)
		}
		if _, ok := seen[name]; !ok {
			files = append(files, item)
		}
		seen[name] = item
	}
	if len(files) == 0 {
		return nil, nil, errors.New("the index names no files")
	}
	return files, seen, nil
}

func joinURL(base, name string) string {
	return strings.TrimRight(base, "/") + "/" + url.PathEscape(name)
}

// ---- sync ----

type Syncer struct {
	cfg    *Config
	client *http.Client
	logger *log.Logger
	mu     sync.Mutex
}

func (s *Syncer) Sync() (Stats, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	lock, err := acquireSyncLock(s.cfg.DataDir)
	if err != nil {
		return Stats{}, err
	}
	defer lock.release()

	if s.cfg.Source == "github" {
		return s.syncGitHub()
	}
	return s.syncMirror()
}

func (s *Syncer) syncMirror() (Stats, error) {
	indexData, upstream, err := s.fetchIndex()
	if err != nil {
		return Stats{}, err
	}
	files, _, err := parseIndex(indexData)
	if err != nil {
		return Stats{}, err
	}
	stats := Stats{Files: len(files), IndexSize: len(indexData), Upstream: upstream}
	s.logger.Printf("index from %s: %d files, %d bytes", upstream, stats.Files, len(indexData))

	manifest := loadManifest(s.cfg.DataDir)
	for _, item := range files {
		path := filepath.Join(s.cfg.DataDir, item.Name)
		if !s.cfg.Force && s.fileCurrent(path, item, manifest, true) {
			stats.Skipped++
			continue
		}
		s.logger.Printf("download: %s (%d bytes)", item.Name, item.Size)
		if err := s.download(item); err != nil {
			return stats, err
		}
		if !s.fileCurrent(path, item, manifest, false) {
			return stats, fmt.Errorf("%s did not verify after the download", item.Name)
		}
		stats.Downloaded++
		stats.Bytes += item.Size
	}

	indexSHA := sha256.Sum256(indexData)
	if err := writeAtomic(filepath.Join(s.cfg.DataDir, indexName), indexData); err != nil {
		return stats, err
	}
	stats.IndexSHA = hex.EncodeToString(indexSHA[:])

	// Drop manifest entries of files that left the index.
	for name := range manifest.Files {
		found := false
		for _, item := range files {
			if item.Name == name {
				found = true
				break
			}
		}
		if !found {
			delete(manifest.Files, name)
		}
	}
	if err := saveManifest(s.cfg.DataDir, manifest); err != nil {
		s.logger.Printf("manifest: %v", err)
	}
	if err := writeState(s.cfg.DataDir, stats); err != nil {
		s.logger.Printf("state: %v", err)
	}
	s.logger.Printf("sync done: %s", stats.Summary())
	return stats, nil
}

// ---- github source ----

type githubTreeEntry struct {
	Path string `json:"path"`
	Type string `json:"type"`
	Size int64  `json:"size"`
	SHA  string `json:"sha"`
}

type githubTree struct {
	Tree      []githubTreeEntry `json:"tree"`
	Truncated bool              `json:"truncated"`
}

type githubCores struct {
	Cores []struct {
		File  string `json:"file"`
		Group string `json:"group"`
	} `json:"cores"`
}

type firmwareInfo struct {
	File    string
	Board   int
	Version string
	Size    int64
	SHA256  string
}

type coreIndexLine struct {
	File  string
	ID    string
	Build string
	Mask  uint16
	Size  int64
	SHA   string
	Name  string
	Group string
}

func (s *Syncer) syncGitHub() (Stats, error) {
	files, err := s.githubFiles()
	if err != nil {
		return Stats{}, err
	}
	groups, err := s.githubGroups()
	if err != nil {
		s.logger.Printf("groups: %v", err)
		groups = map[string]string{}
	}
	stats := Stats{
		Files:    len(files),
		Upstream: fmt.Sprintf("github:%s@%s", s.cfg.Repo, s.cfg.Branch),
	}
	manifest := loadManifest(s.cfg.DataDir)
	for i := range files {
		rf := &files[i]
		sha, downloaded, err := s.ensureGitHubFile(rf, manifest)
		if err != nil {
			return stats, err
		}
		rf.SHA256 = sha
		if downloaded {
			stats.Downloaded++
			stats.Bytes += rf.Size
		} else {
			stats.Skipped++
		}
	}

	indexData, err := buildGitHubIndex(s.cfg.DataDir, files, groups)
	if err != nil {
		return stats, err
	}
	stats.IndexSize = len(indexData)
	indexSHA := sha256.Sum256(indexData)
	stats.IndexSHA = hex.EncodeToString(indexSHA[:])
	if err := writeAtomic(filepath.Join(s.cfg.DataDir, indexName), indexData); err != nil {
		return stats, err
	}

	keep := make(map[string]bool, len(files))
	for _, rf := range files {
		keep[rf.Name] = true
	}
	for name := range manifest.Files {
		if !keep[name] {
			delete(manifest.Files, name)
		}
	}
	if err := saveManifest(s.cfg.DataDir, manifest); err != nil {
		s.logger.Printf("manifest: %v", err)
	}
	if err := writeState(s.cfg.DataDir, stats); err != nil {
		s.logger.Printf("state: %v", err)
	}
	s.logger.Printf("sync done: %s", stats.Summary())
	return stats, nil
}

func (s *Syncer) githubFiles() ([]RemoteFile, error) {
	tree, err := s.fetchGitHubTree()
	if err != nil {
		return nil, err
	}
	rawBase := fmt.Sprintf("https://raw.githubusercontent.com/%s/%s/", s.cfg.Repo, s.cfg.Branch)
	seen := map[string]bool{}
	var files []RemoteFile
	for _, e := range tree.Tree {
		if e.Type != "blob" {
			continue
		}
		lower := strings.ToLower(e.Path)
		rel := e.Path
		if i := strings.IndexByte(rel, '/'); i >= 0 {
			rel = rel[i+1:]
		}
		var kind string
		switch {
		case strings.HasPrefix(e.Path, "cores/") && !strings.Contains(rel, "/") && strings.HasSuffix(lower, ".kg"):
			kind = "core"
		case strings.HasPrefix(e.Path, "firmware/") && !strings.Contains(rel, "/") && strings.HasSuffix(lower, ".kgfw"):
			kind = "fwimage"
		default:
			continue
		}
		name := path.Base(e.Path)
		if !safeName(name) {
			s.logger.Printf("github: skipping unsafe name %q", e.Path)
			continue
		}
		if seen[name] {
			return nil, fmt.Errorf("github: duplicate file name %q", name)
		}
		seen[name] = true
		files = append(files, RemoteFile{
			Name:   name,
			Path:   e.Path,
			Size:   e.Size,
			GitSHA: e.SHA,
			URL:    rawBase + escapePath(e.Path) + "?v=" + e.SHA,
			Kind:   kind,
		})
	}
	if len(files) == 0 {
		return nil, errors.New("github: no cores found")
	}
	sort.Slice(files, func(i, j int) bool {
		if files[i].Kind != files[j].Kind {
			return files[i].Kind == "fwimage"
		}
		return files[i].Name < files[j].Name
	})
	return files, nil
}

func (s *Syncer) fetchGitHubTree() (githubTree, error) {
	api := fmt.Sprintf("https://api.github.com/repos/%s/git/trees/%s?recursive=1",
		s.cfg.Repo, url.PathEscape(s.cfg.Branch))
	req, err := http.NewRequest(http.MethodGet, api, nil)
	if err != nil {
		return githubTree{}, err
	}
	req.Header.Set("User-Agent", "karabas-mirror-win/"+version)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("Accept-Encoding", "identity")
	if s.cfg.GitHubToken != "" {
		req.Header.Set("Authorization", "Bearer "+s.cfg.GitHubToken)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return githubTree{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return githubTree{}, err
	}
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(body))
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return githubTree{}, fmt.Errorf("GitHub API: HTTP %d: %s", resp.StatusCode, msg)
	}
	var tree githubTree
	if err := json.Unmarshal(body, &tree); err != nil {
		return githubTree{}, fmt.Errorf("GitHub API: %v", err)
	}
	if tree.Truncated {
		return githubTree{}, errors.New("GitHub API: tree is truncated")
	}
	return tree, nil
}

func (s *Syncer) githubGroups() (map[string]string, error) {
	u := fmt.Sprintf("https://raw.githubusercontent.com/%s/%s/cores.json",
		s.cfg.Repo, s.cfg.Branch)
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "karabas-mirror-win/"+version)
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("Cache-Control", "no-cache")
	req.Header.Set("Pragma", "no-cache")
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var cj githubCores
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&cj); err != nil {
		return nil, err
	}
	groups := make(map[string]string, len(cj.Cores))
	for _, c := range cj.Cores {
		groups[c.File] = c.Group
	}
	return groups, nil
}

func (s *Syncer) ensureGitHubFile(rf *RemoteFile, manifest *Manifest) (string, bool, error) {
	pathName := filepath.Join(s.cfg.DataDir, rf.Name)
	if !s.cfg.Force {
		if sha, ok := s.gitHubCurrent(pathName, rf, manifest); ok {
			return sha, false, nil
		}
	}
	part := pathName + ".part"
	if s.cfg.Force {
		_ = os.Remove(part)
	} else if sha, ok := s.gitHubPartCurrent(part, rf, manifest); ok {
		return sha, true, nil
	}
	s.logger.Printf("download: %s (%d bytes)", rf.Name, rf.Size)
	var lastErr error
	for attempt := 1; attempt <= s.cfg.Retries; attempt++ {
		if sha, ok := s.gitHubPartCurrent(part, rf, manifest); ok {
			return sha, true, nil
		}
		if err := s.downloadRaw(rf.URL, part, rf.Size); err != nil {
			lastErr = err
			s.logger.Printf("download %s (try %d): %v", rf.Name, attempt, err)
			if attempt < s.cfg.Retries {
				time.Sleep(time.Duration(attempt) * 2 * time.Second)
			}
			continue
		}
		st, err := os.Stat(part)
		if err != nil {
			lastErr = err
			continue
		}
		gitSHA, sha256, err := hashFileGit(part, st.Size())
		if err != nil {
			lastErr = err
			_ = os.Remove(part)
			continue
		}
		if rf.Size == 0 {
			rf.Size = st.Size()
		}
		if gitSHA != rf.GitSHA {
			lastErr = fmt.Errorf("git blob sha mismatch: got %s, want %s", gitSHA, rf.GitSHA)
			_ = os.Remove(part)
			s.logger.Printf("download %s (try %d): %v", rf.Name, attempt, lastErr)
			if attempt < s.cfg.Retries {
				time.Sleep(time.Duration(attempt) * 2 * time.Second)
			}
			continue
		}
		if err := replaceFile(part, pathName); err != nil {
			lastErr = err
			continue
		}
		st, err = os.Stat(pathName)
		if err != nil {
			lastErr = err
			continue
		}
		manifest.Files[rf.Name] = ManifestFile{
			Size: st.Size(), SHA256: sha256, GitSHA: rf.GitSHA, MtimeNs: st.ModTime().UnixNano(),
		}
		return sha256, true, nil
	}
	return "", false, fmt.Errorf("cannot download %s: %v", rf.Name, lastErr)
}

func (s *Syncer) gitHubCurrent(pathName string, rf *RemoteFile, manifest *Manifest) (string, bool) {
	st, err := os.Lstat(pathName)
	if err != nil || !st.Mode().IsRegular() {
		return "", false
	}
	if rf.Size > 0 && st.Size() != rf.Size {
		return "", false
	}
	if !s.cfg.Verify && manifest != nil {
		if c, ok := manifest.Files[rf.Name]; ok &&
			c.Size == st.Size() && c.GitSHA == rf.GitSHA &&
			c.SHA256 != "" && c.MtimeNs == st.ModTime().UnixNano() {
			return c.SHA256, true
		}
	}
	gitSHA, sha256, err := hashFileGit(pathName, st.Size())
	if err != nil || gitSHA != rf.GitSHA {
		return "", false
	}
	if rf.Size == 0 {
		rf.Size = st.Size()
	}
	if manifest != nil {
		manifest.Files[rf.Name] = ManifestFile{
			Size: st.Size(), SHA256: sha256, GitSHA: rf.GitSHA, MtimeNs: st.ModTime().UnixNano(),
		}
	}
	return sha256, true
}

func (s *Syncer) gitHubPartCurrent(part string, rf *RemoteFile, manifest *Manifest) (string, bool) {
	st, err := os.Stat(part)
	if err != nil || !st.Mode().IsRegular() {
		return "", false
	}
	if rf.Size > 0 && st.Size() != rf.Size {
		return "", false
	}
	gitSHA, sha256, err := hashFileGit(part, st.Size())
	if err != nil || gitSHA != rf.GitSHA {
		return "", false
	}
	if rf.Size == 0 {
		rf.Size = st.Size()
	}
	pathName := filepath.Join(s.cfg.DataDir, rf.Name)
	if err := replaceFile(part, pathName); err != nil {
		return "", false
	}
	st, err = os.Stat(pathName)
	if err != nil {
		return "", false
	}
	manifest.Files[rf.Name] = ManifestFile{
		Size: st.Size(), SHA256: sha256, GitSHA: rf.GitSHA, MtimeNs: st.ModTime().UnixNano(),
	}
	return sha256, true
}

func (s *Syncer) downloadRaw(u, part string, wantSize int64) error {
	start := int64(0)
	if st, err := os.Stat(part); err == nil {
		start = st.Size()
	}
	if wantSize > 0 && start >= wantSize {
		_ = os.Remove(part)
		start = 0
	}
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "karabas-mirror-win/"+version)
	req.Header.Set("Accept-Encoding", "identity")
	if start > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", start))
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		_ = os.Remove(part)
		return errors.New("HTTP 416, restarting from zero")
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	flags := os.O_CREATE | os.O_WRONLY
	if start > 0 && resp.StatusCode == http.StatusPartialContent {
		flags |= os.O_APPEND
	} else {
		flags |= os.O_TRUNC
	}
	f, err := os.OpenFile(part, flags, 0o644)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(f, resp.Body)
	syncErr := f.Sync()
	closeErr := f.Close()
	if copyErr != nil {
		return copyErr
	}
	if syncErr != nil {
		return syncErr
	}
	if closeErr != nil {
		return closeErr
	}
	st, err := os.Stat(part)
	if err != nil {
		return err
	}
	if wantSize > 0 && st.Size() != wantSize {
		if st.Size() > wantSize {
			_ = os.Remove(part)
		}
		return fmt.Errorf("size %d, expected %d", st.Size(), wantSize)
	}
	return nil
}

func hashFileGit(pathName string, size int64) (string, string, error) {
	f, err := os.Open(pathName)
	if err != nil {
		return "", "", err
	}
	defer f.Close()
	h1 := sha1.New()
	_, _ = fmt.Fprintf(h1, "blob %d\x00", size)
	h256 := sha256.New()
	if _, err := io.Copy(io.MultiWriter(h1, h256), f); err != nil {
		return "", "", err
	}
	return hex.EncodeToString(h1.Sum(nil)), hex.EncodeToString(h256.Sum(nil)), nil
}

func escapePath(p string) string {
	parts := strings.Split(p, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return strings.Join(parts, "/")
}

func buildGitHubIndex(dataDir string, files []RemoteFile, groups map[string]string) ([]byte, error) {
	var cores []RemoteFile
	var firmware []RemoteFile
	for _, rf := range files {
		switch rf.Kind {
		case "core":
			cores = append(cores, rf)
		case "fwimage":
			firmware = append(firmware, rf)
		}
	}
	sort.Slice(cores, func(i, j int) bool { return cores[i].Name < cores[j].Name })
	sort.Slice(firmware, func(i, j int) bool { return firmware[i].Name < firmware[j].Name })

	var lines []coreIndexLine
	for _, rf := range cores {
		if rf.SHA256 == "" {
			return nil, fmt.Errorf("%s: no sha256", rf.Name)
		}
		data, err := os.ReadFile(filepath.Join(dataDir, rf.Name))
		if err != nil {
			return nil, err
		}
		got, err := parseKgo2(data, rf.Name, rf.SHA256, groups[rf.Name])
		if err != nil {
			return nil, fmt.Errorf("%s: %v", rf.Name, err)
		}
		lines = append(lines, got...)
	}
	sort.Slice(lines, func(i, j int) bool {
		if lines[i].File != lines[j].File {
			return lines[i].File < lines[j].File
		}
		return lines[i].Mask < lines[j].Mask
	})

	var fw []firmwareInfo
	for _, rf := range firmware {
		if rf.SHA256 == "" {
			return nil, fmt.Errorf("%s: no sha256", rf.Name)
		}
		data, err := os.ReadFile(filepath.Join(dataDir, rf.Name))
		if err != nil {
			return nil, err
		}
		info, err := parseFirmware(data, rf.Name, rf.SHA256)
		if err != nil {
			return nil, fmt.Errorf("%s: %v", rf.Name, err)
		}
		fw = append(fw, info)
	}
	sort.Slice(fw, func(i, j int) bool { return fw[i].Board < fw[j].Board })

	var buf bytes.Buffer
	buf.WriteString("# karabas.uk core mirror, format 4\n")
	buf.WriteString("# core\tfile\tid\tbuild\tmask\tsize\tsha256\tname\tgroup / firmware\ttag\tdate / fwimage\tfile\tboard\tversion\tsize\tsha256\n")
	if len(fw) > 0 {
		latest := fw[0].Version
		for _, f := range fw[1:] {
			if f.Version > latest {
				latest = f.Version
			}
		}
		fmt.Fprintf(&buf, "firmware\tv%s\t%s\n", latest, firmwareDate(latest))
		for _, f := range fw {
			fmt.Fprintf(&buf, "fwimage\t%s\t%d\t%s\t%d\t%s\n",
				f.File, f.Board, f.Version, f.Size, f.SHA256)
		}
	}
	for _, l := range lines {
		fmt.Fprintf(&buf, "core\t%s\t%s\t%s\t%x\t%d\t%s\t%s\t%s\n",
			l.File, l.ID, l.Build, l.Mask, l.Size, l.SHA, l.Name, l.Group)
	}
	if len(lines) == 0 {
		return nil, errors.New("no valid cores in the index")
	}
	return buf.Bytes(), nil
}

func parseKgo2(data []byte, file, sha, group string) ([]coreIndexLine, error) {
	if len(data) < 32 || string(data[:4]) != "kgo2" {
		return nil, errors.New("not a kgo2 file")
	}
	headerSize := int(le16(data[6:]))
	count := int(le16(data[8:]))
	entrySize := int(le16(data[10:]))
	if headerSize < 32 || headerSize > len(data) || entrySize < 16 ||
		count <= 0 || count > 64 || headerSize+count*entrySize > len(data) {
		return nil, errors.New("bad kgo2 header")
	}
	var stringsSec []byte
	type coreSec struct {
		mask uint16
		sec  []byte
	}
	var secs []coreSec
	for i := 0; i < count; i++ {
		e := data[headerSize+i*entrySize : headerSize+(i+1)*entrySize]
		typ := le16(e)
		mask := le16(e[2:])
		ofs := int(le32(e[4:]))
		ln := int(le32(e[8:]))
		if ofs < 0 || ln < 0 || ofs > len(data) || ln > len(data)-ofs {
			return nil, errors.New("bad kgo2 section")
		}
		switch typ {
		case 1:
			stringsSec = data[ofs : ofs+ln]
		case 2:
			secs = append(secs, coreSec{mask: mask, sec: data[ofs : ofs+ln]})
		}
	}
	if stringsSec == nil || len(secs) == 0 {
		return nil, errors.New("kgo2 without strings or CORE")
	}
	var out []coreIndexLine
	for _, s := range secs {
		if len(s.sec) < 16 {
			return nil, errors.New("short kgo2 CORE record")
		}
		if s.mask == 0 {
			continue
		}
		out = append(out, coreIndexLine{
			File:  file,
			ID:    kgString(stringsSec, le16(s.sec[2:])),
			Name:  kgString(stringsSec, le16(s.sec[4:])),
			Build: kgString(stringsSec, le16(s.sec[6:])),
			Mask:  s.mask,
			Size:  int64(len(data)),
			SHA:   sha,
			Group: group,
		})
	}
	if len(out) == 0 {
		return nil, errors.New("kgo2 without a usable CORE record")
	}
	return out, nil
}

func parseFirmware(data []byte, file, sha string) (firmwareInfo, error) {
	if len(data) < 40 || binary.LittleEndian.Uint32(data[0:4]) != 0x5746474B {
		return firmwareInfo{}, errors.New("not a KGFW image")
	}
	layout := le16(data[4:])
	board := int(data[6])
	progSize := int64(le32(data[12:]))
	version := strings.TrimRight(string(data[20:36]), "\x00 ")
	if layout != 2 || board < 1 || board > 3 || version == "" || progSize <= 0 {
		return firmwareInfo{}, errors.New("bad KGFW header")
	}
	if progSize+256 != int64(len(data)) {
		return firmwareInfo{}, fmt.Errorf("KGFW size %d, file %d", progSize, len(data))
	}
	return firmwareInfo{
		File: file, Board: board, Version: version, Size: int64(len(data)), SHA256: sha,
	}, nil
}

func firmwareDate(version string) string {
	if len(version) < 6 {
		return ""
	}
	for i := 0; i < 6; i++ {
		if version[i] < '0' || version[i] > '9' {
			return ""
		}
	}
	return "20" + version[0:2] + "-" + version[2:4] + "-" + version[4:6]
}

func kgString(stringsSec []byte, ref uint16) string {
	if int(ref) >= len(stringsSec) {
		return ""
	}
	rest := stringsSec[ref:]
	if i := bytes.IndexByte(rest, 0); i >= 0 {
		return string(rest[:i])
	}
	return ""
}

func le16(b []byte) uint16 { return binary.LittleEndian.Uint16(b) }
func le32(b []byte) uint32 { return binary.LittleEndian.Uint32(b) }

func (s *Syncer) fetchIndex() ([]byte, string, error) {
	var errs []string
	for _, base := range s.cfg.Upstreams {
		u := joinURL(base, indexName)
		req, err := http.NewRequest(http.MethodGet, u, nil)
		if err != nil {
			errs = append(errs, err.Error())
			continue
		}
		req.Header.Set("User-Agent", "karabas-mirror-win/"+version)
		req.Header.Set("Accept-Encoding", "identity")
		req.Header.Set("Cache-Control", "no-cache")
		req.Header.Set("Pragma", "no-cache")
		resp, err := s.client.Do(req)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", u, err))
			continue
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, maxIndexBytes+1))
		resp.Body.Close()
		if readErr != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", u, readErr))
			continue
		}
		if resp.StatusCode != http.StatusOK {
			errs = append(errs, fmt.Sprintf("%s: HTTP %d", u, resp.StatusCode))
			continue
		}
		if len(data) > maxIndexBytes {
			errs = append(errs, fmt.Sprintf("%s: index too large", u))
			continue
		}
		if !bytes.HasPrefix(data, []byte("# karabas.uk core mirror")) {
			errs = append(errs, fmt.Sprintf("%s: not a Karabas index", u))
			continue
		}
		if _, _, err := parseIndex(data); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", u, err))
			continue
		}
		return data, base, nil
	}
	return nil, "", fmt.Errorf("no upstream index: %s", strings.Join(errs, "; "))
}

func (s *Syncer) download(item MirrorFile) error {
	path := filepath.Join(s.cfg.DataDir, item.Name)
	part := path + ".part"
	if s.fileCurrent(part, item, nil, false) {
		return replaceFile(part, path)
	}
	var lastErr error
	for attempt := 1; attempt <= s.cfg.Retries; attempt++ {
		if s.fileCurrent(part, item, nil, false) {
			return replaceFile(part, path)
		}
		for _, base := range s.cfg.Upstreams {
			if err := s.downloadFrom(base, item, part); err != nil {
				lastErr = err
				s.logger.Printf("download %s from %s (try %d): %v", item.Name, base, attempt, err)
				continue
			}
			if !s.fileCurrent(part, item, nil, false) {
				_ = os.Remove(part)
				lastErr = fmt.Errorf("size or sha256 mismatch")
				s.logger.Printf("download %s from %s (try %d): %v", item.Name, base, attempt, lastErr)
				continue
			}
			return replaceFile(part, path)
		}
		if attempt < s.cfg.Retries {
			time.Sleep(time.Duration(attempt) * 2 * time.Second)
		}
	}
	return fmt.Errorf("cannot download %s: %v", item.Name, lastErr)
}

func (s *Syncer) downloadFrom(base string, item MirrorFile, part string) error {
	start := int64(0)
	if st, err := os.Stat(part); err == nil {
		start = st.Size()
	}
	if start >= item.Size {
		_ = os.Remove(part)
		start = 0
	}
	u := joinURL(base, item.Name) + "?v=" + item.SHA256[:8]
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "karabas-mirror-win/"+version)
	req.Header.Set("Accept-Encoding", "identity")
	if start > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", start))
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		_ = os.Remove(part)
		return fmt.Errorf("HTTP 416, restarting from zero")
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	flags := os.O_CREATE | os.O_WRONLY
	if start > 0 && resp.StatusCode == http.StatusPartialContent {
		flags |= os.O_APPEND
	} else {
		flags |= os.O_TRUNC
		start = 0
	}
	f, err := os.OpenFile(part, flags, 0o644)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(f, resp.Body)
	syncErr := f.Sync()
	closeErr := f.Close()
	if copyErr != nil {
		return copyErr
	}
	if syncErr != nil {
		return syncErr
	}
	if closeErr != nil {
		return closeErr
	}
	st, err := os.Stat(part)
	if err != nil {
		return err
	}
	if st.Size() != item.Size {
		if st.Size() > item.Size {
			_ = os.Remove(part)
		}
		return fmt.Errorf("size %d, expected %d", st.Size(), item.Size)
	}
	return nil
}

func (s *Syncer) fileCurrent(path string, item MirrorFile, manifest *Manifest, allowCache bool) bool {
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || st.Size() != item.Size {
		return false
	}
	if allowCache && !s.cfg.Verify && manifest != nil {
		if c, ok := manifest.Files[item.Name]; ok &&
			c.Size == item.Size && c.SHA256 == item.SHA256 && c.MtimeNs == st.ModTime().UnixNano() {
			return true
		}
	}
	sum, err := hashFile(path)
	if err != nil || sum != item.SHA256 {
		return false
	}
	if manifest != nil {
		manifest.Files[item.Name] = ManifestFile{
			Size: item.Size, SHA256: item.SHA256, MtimeNs: st.ModTime().UnixNano(),
		}
	}
	return true
}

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

func replaceFile(src, dst string) error {
	var err error
	for i := 0; i < 10; i++ {
		err = os.Rename(src, dst)
		if err == nil {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return err
}

// ---- manifest, state, lock ----

func loadManifest(dir string) *Manifest {
	m := &Manifest{Version: 1, Files: map[string]ManifestFile{}}
	data, err := os.ReadFile(filepath.Join(dir, manifestName))
	if err != nil {
		return m
	}
	var got Manifest
	if json.Unmarshal(data, &got) == nil && got.Version == 1 && got.Files != nil {
		return &got
	}
	return m
}

func saveManifest(dir string, m *Manifest) error {
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return writeAtomic(filepath.Join(dir, manifestName), data)
}

func writeState(dir string, stats Stats) error {
	st := State{
		LastSync:    time.Now().UTC().Format(time.RFC3339),
		IndexSize:   stats.IndexSize,
		IndexSHA256: stats.IndexSHA,
		Files:       stats.Files,
		Downloaded:  stats.Downloaded,
		Skipped:     stats.Skipped,
		Bytes:       stats.Bytes,
		Upstream:    stats.Upstream,
		Version:     version,
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return writeAtomic(filepath.Join(dir, stateName), data)
}

func writeAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	if err := replaceFile(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

type syncLock struct {
	file *os.File
	path string
}

func acquireSyncLock(dir string) (*syncLock, error) {
	path := filepath.Join(dir, lockName)
	for i := 0; i < 2; i++ {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err == nil {
			_, _ = fmt.Fprintf(f, "%d %s\n", os.Getpid(), time.Now().Format(time.RFC3339))
			_ = f.Sync()
			return &syncLock{file: f, path: path}, nil
		}
		if !os.IsExist(err) {
			return nil, err
		}
		if st, e := os.Stat(path); e == nil && time.Since(st.ModTime()) > 6*time.Hour {
			_ = os.Remove(path)
			continue
		}
		return nil, fmt.Errorf("another sync is running (%s)", path)
	}
	return nil, fmt.Errorf("cannot take the sync lock")
}

func (l *syncLock) release() {
	if l.file != nil {
		_ = l.file.Close()
	}
	_ = os.Remove(l.path)
}

// ---- unique visitors ----

// visitorState is what visitors.json holds: a random salt, the total and the
// set of truncated HMACs of the addresses already seen.  Addresses themselves
// are never stored, so the file cannot be turned back into a visitor list.
type visitorState struct {
	Version int      `json:"version"`
	Salt    string   `json:"salt"`
	Unique  int      `json:"unique"`
	Seen    []string `json:"seen"`
}

type Visitors struct {
	mu     sync.Mutex
	path   string
	logger *log.Logger
	salt   string
	seen   map[string]struct{}
	unique int
}

func newVisitors(dataDir string, logger *log.Logger) *Visitors {
	v := &Visitors{
		path:   filepath.Join(dataDir, visitorName),
		logger: logger,
		seen:   make(map[string]struct{}),
	}
	v.load()
	return v
}

// Unique returns the total number of unique visitors seen so far.
func (v *Visitors) Unique() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.unique
}

// Add counts an address once and reports whether it was new.
func (v *Visitors) Add(address string) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.salt == "" {
		buf := make([]byte, 16)
		if _, err := rand.Read(buf); err != nil {
			v.logger.Printf("visitors: no random salt: %v", err)
			return false
		}
		v.salt = hex.EncodeToString(buf)
	}
	digest := visitorDigest(v.salt, address)
	if digest == "" {
		return false
	}
	if _, ok := v.seen[digest]; ok {
		return false
	}
	v.seen[digest] = struct{}{}
	v.unique++
	v.saveLocked()
	v.logger.Printf("unique visitors: %d", v.unique)
	return true
}

func (v *Visitors) load() {
	data, err := os.ReadFile(v.path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			v.logger.Printf("visitors: %v", err)
		}
		return
	}
	var st visitorState
	if err := json.Unmarshal(data, &st); err != nil || st.Version != visitorVersion {
		backup := v.path + ".bak"
		if err := os.Rename(v.path, backup); err == nil {
			v.logger.Printf("visitors: unreadable %s moved to %s", v.path, backup)
		}
		return
	}
	v.salt = st.Salt
	for _, item := range st.Seen {
		v.seen[item] = struct{}{}
	}
	v.unique = st.Unique
	if len(v.seen) > v.unique {
		v.unique = len(v.seen)
	}
}

func (v *Visitors) saveLocked() {
	st := visitorState{
		Version: visitorVersion,
		Salt:    v.salt,
		Unique:  v.unique,
		Seen:    make([]string, 0, len(v.seen)),
	}
	for item := range v.seen {
		st.Seen = append(st.Seen, item)
	}
	data, err := json.Marshal(st)
	if err != nil {
		v.logger.Printf("visitors: %v", err)
		return
	}
	tmp := v.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		v.logger.Printf("visitors: cannot save %s: %v", v.path, err)
		return
	}
	if err := os.Rename(tmp, v.path); err != nil {
		v.logger.Printf("visitors: cannot save %s: %v", v.path, err)
	}
}

// canonicalAddress normalises a client address; IPv6 is folded to its /64
// prefix because privacy addresses rotate while the prefix stays the same.
func canonicalAddress(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	host := raw
	if h, _, err := net.SplitHostPort(raw); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	ip := net.ParseIP(host)
	if ip == nil {
		return ""
	}
	if v4 := ip.To4(); v4 != nil {
		return v4.String()
	}
	return ip.Mask(net.CIDRMask(64, 128)).String()
}

func visitorDigest(salt, address string) string {
	canon := canonicalAddress(address)
	if canon == "" {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(salt))
	mac.Write([]byte(canon))
	return hex.EncodeToString(mac.Sum(nil))[:16]
}

// ---- HTTP server ----

type Server struct {
	cfg      *Config
	logger   *log.Logger
	visitors *Visitors
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	switch {
	case r.URL.Path == "/healthz":
		s.health(w, r)
	case r.URL.Path == "/dl/cores/index.txt":
		s.index(w, r)
	case strings.HasPrefix(r.URL.Path, "/dl/cores/"):
		s.file(w, r)
	default:
		http.Error(w, "not found", http.StatusNotFound)
	}
}

func (s *Server) index(w http.ResponseWriter, r *http.Request) {
	path := filepath.Join(s.cfg.DataDir, indexName)
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() {
		http.Error(w, "the mirror has not been synced yet", http.StatusServiceUnavailable)
		return
	}
	f, err := os.Open(path)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "text/plain")
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeContent(w, r, indexName, st.ModTime(), f)
}

func (s *Server) file(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/dl/cores/")
	if strings.ContainsAny(name, `/\`) || !safeName(name) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	path := filepath.Join(s.cfg.DataDir, name)
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	f, err := os.Open(path)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "public, max-age=14400")
	http.ServeContent(w, r, name, st.ModTime(), f)
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	indexOK := false
	if st, err := os.Lstat(filepath.Join(s.cfg.DataDir, indexName)); err == nil && st.Mode().IsRegular() {
		indexOK = true
	}
	var state map[string]any
	if data, err := os.ReadFile(filepath.Join(s.cfg.DataDir, stateName)); err == nil {
		_ = json.Unmarshal(data, &state)
	}
	if state == nil {
		state = map[string]any{}
	}
	state["ok"] = indexOK
	if s.visitors != nil {
		state["unique_visitors"] = s.visitors.Unique()
	}
	w.Header().Set("Content-Type", "application/json")
	if !indexOK {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	_ = json.NewEncoder(w).Encode(state)
}

func syncLoop(ctx context.Context, s *Syncer) {
	if !s.cfg.NoInitialSync {
		if _, err := s.Sync(); err != nil {
			s.logger.Printf("initial sync failed: %v", err)
		}
	}
	if s.cfg.SyncEvery <= 0 {
		return
	}
	t := time.NewTicker(s.cfg.SyncEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if _, err := s.Sync(); err != nil {
				s.logger.Printf("sync failed: %v", err)
			}
		}
	}
}

type loggingHandler struct {
	next     http.Handler
	logger   *log.Logger
	visitors *Visitors
}

func (h *loggingHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	rec := &responseRecorder{ResponseWriter: w, status: http.StatusOK}
	h.next.ServeHTTP(rec, r)
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if strings.HasPrefix(r.URL.Path, "/dl/cores/") &&
		(r.Method == http.MethodGet || r.Method == http.MethodHead) &&
		(rec.status == http.StatusOK || rec.status == http.StatusPartialContent) {
		if h.visitors != nil {
			h.visitors.Add(host)
		}
	}
	// Successful requests are counted by the visitor counter; the access log
	// keeps errors only, to stay readable on a busy mirror.
	if rec.status >= 400 {
		h.logger.Printf("%s %s %s %d %d %s", host, r.Method, r.URL.RequestURI(),
			rec.status, rec.bytes, time.Since(start).Round(time.Millisecond))
	}
}

type responseRecorder struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (r *responseRecorder) WriteHeader(code int) {
	if code >= 100 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *responseRecorder) Write(b []byte) (int, error) {
	n, err := r.ResponseWriter.Write(b)
	r.bytes += int64(n)
	return n, err
}

func (r *responseRecorder) ReadFrom(src io.Reader) (int64, error) {
	n, err := io.Copy(r.ResponseWriter, src)
	r.bytes += n
	return n, err
}
