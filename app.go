package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	goRuntime "runtime"
	"strings"
	"sync"
	"time"

	"github.com/wailsapp/wails/v2/pkg/runtime"
	"github.com/xiaochun-z/driftsync/internal/auth"
	"github.com/xiaochun-z/driftsync/internal/config"
	"github.com/xiaochun-z/driftsync/internal/graph"
	"github.com/xiaochun-z/driftsync/internal/store"
	"github.com/xiaochun-z/driftsync/internal/syncer"
)

// App struct
type App struct {
	ctx           context.Context
	syncCtx       context.Context
	cancelFn      context.CancelFunc
	remoteCancels map[int]context.CancelFunc
	nextRemoteID  int
	opBusy        bool
	syncMu        sync.Mutex
	syncWg        sync.WaitGroup
	remoteWg      sync.WaitGroup

	stateMu       sync.Mutex
	sharedDB      *sql.DB
	sharedDBPath  string
	sharedAuth    *auth.DeviceCodeClient
	sharedAuthKey string
}

// isDangerousPath checks whether a path is root, user home, current directory, or a critical system directory.
func isDangerousPath(p string) bool {
	clean := filepath.Clean(p)
	if clean == "" || clean == "." || clean == "/" || clean == "\\" {
		return true
	}

	// Check volume/drive root (e.g. "C:\", "/", "D:\")
	vol := filepath.VolumeName(clean)
	if vol != "" && (clean == vol || clean == vol+"\\" || clean == vol+"/") {
		return true
	}

	// Check user home directory
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if samePath(home, clean) {
			return true
		}
	}

	// Check current working directory
	if wd, err := os.Getwd(); err == nil && wd != "" {
		if samePath(wd, clean) {
			return true
		}
	}

	// Check critical system directories
	lower := strings.ToLower(clean)
	systemDirs := []string{
		"c:\\windows", "c:\\program files", "c:\\program files (x86)",
		"/bin", "/sbin", "/usr", "/usr/bin", "/etc", "/var", "/lib", "/sys", "/proc",
		"/system", "/library", "/applications",
	}
	for _, sys := range systemDirs {
		if lower == sys || strings.HasPrefix(lower, sys+"\\") || strings.HasPrefix(lower, sys+"/") {
			return true
		}
	}

	return false
}

// samePath compares cleaned paths using Windows' case-insensitive semantics.
func samePath(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	if goRuntime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// NewApp creates a new App application struct
func NewApp() *App {
	return &App{}
}

// startup is called when the app starts. The context is saved
// so we can call the runtime methods
func (a *App) startup(ctx context.Context) {
	a.ctx = ctx
}

// shutdown gracefully stops any active sync/remote requests and closes the DB.
func (a *App) shutdown(ctx context.Context) {
	a.StopSync()
	done := make(chan struct{})
	go func() {
		a.syncWg.Wait()
		a.remoteWg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
	a.closeSharedState()
}

func (a *App) emitEvent(name string, data ...interface{}) {
	if a.ctx != nil {
		runtime.EventsEmit(a.ctx, name, data...)
	}
}

// acquireDBLocked returns the shared SQLite handle for dbPath.
// Caller must hold a.stateMu.
func (a *App) acquireDBLocked(dbPath string) (*sql.DB, error) {
	if a.sharedDB != nil && samePath(a.sharedDBPath, dbPath) {
		return a.sharedDB, nil
	}
	if a.sharedDB != nil {
		_ = a.sharedDB.Close()
		a.sharedDB = nil
		a.sharedDBPath = ""
		a.sharedAuth = nil
		a.sharedAuthKey = ""
	}
	db, err := store.Open(dbPath)
	if err != nil {
		return nil, err
	}
	a.sharedDB = db
	a.sharedDBPath = dbPath
	return db, nil
}

// acquireDB returns the shared SQLite handle for the current workspace DB path,
// ensuring SetMaxOpenConns(1) serializes all operations across StartSync,
// GetRemoteItems, and SaveConfig.
func (a *App) acquireDB(dbPath string) (*sql.DB, error) {
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	return a.acquireDBLocked(dbPath)
}

// acquireDBAndAuth returns the shared DB and DeviceCodeClient for cfg so
// concurrent StartSync and GetRemoteItems share refreshMu and avoid OAuth
// refresh-token rotation races.
func (a *App) acquireDBAndAuth(dbPath string, cfg *config.Config) (*sql.DB, *auth.DeviceCodeClient, error) {
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	db, err := a.acquireDBLocked(dbPath)
	if err != nil {
		return nil, nil, err
	}
	authKey := dbPath + "|" + cfg.Tenant + "|" + cfg.ClientID
	if a.sharedAuth != nil && a.sharedAuthKey == authKey {
		return db, a.sharedAuth, nil
	}
	tokStore := store.NewTokenStore(db)
	authClient := auth.NewDeviceCodeClient(cfg.Tenant, cfg.ClientID, tokStore)
	authClient.OnDeviceCode = func(userCode, verificationURI string) {
		a.emitEvent("deviceCode", map[string]string{
			"userCode":        userCode,
			"verificationURI": verificationURI,
		})
	}
	a.sharedAuth = authClient
	a.sharedAuthKey = authKey
	return db, authClient, nil
}

func (a *App) closeSharedState() {
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	if a.sharedDB != nil {
		_ = a.sharedDB.Close()
		a.sharedDB = nil
	}
	a.sharedDBPath = ""
	a.sharedAuth = nil
	a.sharedAuthKey = ""
}

func (a *App) GetAppVersion() string {
	return Version
}

// cancelAndWaitRemote cancels all in-flight GetRemoteItems requests and waits
// up to timeout for them to release shared DB/auth handles.
func (a *App) cancelAndWaitRemote(timeout time.Duration) error {
	a.syncMu.Lock()
	for _, cancel := range a.remoteCancels {
		cancel()
	}
	a.syncMu.Unlock()

	done := make(chan struct{})
	go func() {
		a.remoteWg.Wait()
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-time.After(timeout):
		return fmt.Errorf("timed out waiting for in-flight remote browse requests to finish")
	}
}

// SetWorkspaceLocation creates or updates the workspace pointer file.
// This allows users to place their configuration in an arbitrary directory.
func (a *App) SetWorkspaceLocation(targetPath string) error {
	a.syncMu.Lock()
	if a.cancelFn != nil || a.opBusy {
		a.syncMu.Unlock()
		return fmt.Errorf("cannot change workspace location while sync or reset is in progress")
	}
	a.opBusy = true
	a.syncMu.Unlock()
	defer func() {
		a.syncMu.Lock()
		a.opBusy = false
		a.syncMu.Unlock()
	}()

	absPath, err := filepath.Abs(targetPath)
	if err != nil {
		return err
	}
	if info, err := os.Stat(absPath); err != nil || !info.IsDir() {
		return fmt.Errorf("target is not a valid directory")
	}

	if err := a.cancelAndWaitRemote(5 * time.Second); err != nil {
		return err
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}

	driftsyncDir := filepath.Join(home, ".driftsync")
	if err := os.MkdirAll(driftsyncDir, 0o700); err != nil {
		return err
	}

	ptrPath := filepath.Join(driftsyncDir, "workspace.txt")
	if err := os.WriteFile(ptrPath, []byte(absPath), 0o600); err != nil {
		return err
	}
	_ = os.Chmod(ptrPath, 0o600)
	a.closeSharedState()
	return nil
}

func getConfigPath() string {
	return filepath.Join(config.GetAppDir(), "config.yaml")
}

func getDBPath() string {
	return filepath.Join(config.GetAppDir(), "driftsync.db")
}

func (a *App) GetConfig() (*config.Config, error) {
	cfgPath := getConfigPath()
	cfg, err := config.Load(cfgPath)
	if err != nil {
		// Only initialize default config when config.yaml does not exist.
		// Never overwrite an existing config file on parse or transient I/O errors.
		if errors.Is(err, os.ErrNotExist) {
			defCfg := config.FromEnvFallback()
			defCfg.IsFirstRun = true
			_ = defCfg.Save(cfgPath)
			return defCfg, nil
		}
		return nil, fmt.Errorf("failed to load config %s: %w", cfgPath, err)
	}
	return cfg, nil
}

func syncRulesKey(s *config.SelectiveYAML) string {
	if s == nil || (len(s.Include) == 0 && len(s.Exclude) == 0) {
		return ""
	}
	return "in:" + strings.Join(s.Include, "|") + ";ex:" + strings.Join(s.Exclude, "|")
}

func (a *App) SaveConfig(cfg *config.Config) error {
	if cfg == nil {
		return fmt.Errorf("configuration cannot be nil")
	}

	a.syncMu.Lock()
	if a.cancelFn != nil {
		a.syncMu.Unlock()
		return fmt.Errorf("cannot save configuration while sync is running")
	}
	if a.opBusy {
		a.syncMu.Unlock()
		return fmt.Errorf("another configuration or reset operation is in progress")
	}
	a.opBusy = true
	a.syncMu.Unlock()
	defer func() {
		a.syncMu.Lock()
		a.opBusy = false
		a.syncMu.Unlock()
	}()

	if err := cfg.Validate(); err != nil {
		return err
	}

	oldCfg, _ := config.Load(getConfigPath())

	rulesChanged := oldCfg != nil && (syncRulesKey(oldCfg.Sync) != syncRulesKey(cfg.Sync) ||
		strings.TrimSpace(oldCfg.SyncListPath) != strings.TrimSpace(cfg.SyncListPath))
	authChanged := oldCfg != nil && (strings.TrimSpace(oldCfg.Tenant) != strings.TrimSpace(cfg.Tenant) ||
		strings.TrimSpace(oldCfg.ClientID) != strings.TrimSpace(cfg.ClientID))

	if authChanged {
		// Stop any in-flight GetRemoteItems (e.g. device-code login or token refresh)
		// before clearing stored tokens so stale auth flows cannot write old tokens back.
		if err := a.cancelAndWaitRemote(5 * time.Second); err != nil {
			return err
		}
	}

	err := cfg.Save(getConfigPath())
	if err != nil {
		return err
	}

	if rulesChanged || authChanged {
		db, err := a.acquireDB(getDBPath())
		if err == nil {
			ctx := a.ctx
			if ctx == nil {
				ctx = context.Background()
			}
			_ = store.SetMeta(ctx, db, "delta_link", "")
			if authChanged {
				_ = store.NewTokenStore(db).Clear(ctx)
				a.stateMu.Lock()
				a.sharedAuth = nil
				a.sharedAuthKey = ""
				a.stateMu.Unlock()
			}
		}
	}

	return nil
}

func (a *App) SelectDirectory() (string, error) {
	return runtime.OpenDirectoryDialog(a.ctx, runtime.OpenDialogOptions{
		Title: "Select Sync Directory",
	})
}

func (a *App) OpenDirectory(dir string) error {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return fmt.Errorf("directory path is empty")
	}
	if goRuntime.GOOS == "windows" && strings.HasPrefix(dir, `\\`) {
		return fmt.Errorf("refusing to open UNC path %q", dir)
	}
	absPath, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	if goRuntime.GOOS == "windows" && strings.HasPrefix(absPath, `\\`) {
		return fmt.Errorf("refusing to open UNC path %q", absPath)
	}

	if info, err := os.Stat(absPath); os.IsNotExist(err) {
		res, err := runtime.MessageDialog(a.ctx, runtime.MessageDialogOptions{
			Type:          runtime.QuestionDialog,
			Title:         "Directory Not Found",
			Message:       fmt.Sprintf("The directory '%s' does not exist.\n\nWould you like to create it?", absPath),
			DefaultButton: "Yes",
			CancelButton:  "No",
		})
		if err != nil {
			return err
		}
		if res != "Yes" {
			return nil
		}
		if err := os.MkdirAll(absPath, 0755); err != nil {
			return fmt.Errorf("failed to create directory: %w", err)
		}
	} else if err != nil {
		return err
	} else if !info.IsDir() {
		return fmt.Errorf("path is not a directory: %s", absPath)
	}

	var cmd string
	var args []string

	switch goRuntime.GOOS {
	case "windows":
		cmd = "explorer"
		args = []string{absPath}
	case "darwin":
		cmd = "open"
		args = []string{absPath}
	default: // linux, bsd, etc
		cmd = "xdg-open"
		args = []string{absPath}
	}

	return exec.Command(cmd, args...).Start()
}

func (a *App) LocateFile(target string) error {
	var absPath string
	switch target {
	case "config.yaml":
		absPath = getConfigPath()
	case "driftsync.db":
		absPath = getDBPath()
	default:
		return fmt.Errorf("unsupported file target %q", target)
	}

	if _, err := os.Stat(absPath); os.IsNotExist(err) {
		if target == "config.yaml" {
			cfg := config.FromEnvFallback()
			if err := cfg.Save(absPath); err != nil {
				return err
			}
		} else {
			// Do not create an empty 0-byte SQLite file; open its parent directory instead.
			return a.OpenDirectory(filepath.Dir(absPath))
		}
	}

	switch goRuntime.GOOS {
	case "windows":
		// explorer.exe splits /select, arguments on commas; fall back to opening the parent folder.
		if strings.Contains(absPath, ",") {
			return exec.Command("explorer", filepath.Dir(absPath)).Start()
		}
		return exec.Command("explorer", "/select,"+absPath).Start()
	case "darwin":
		return exec.Command("open", "-R", absPath).Start()
	default:
		// Attempt dbus-send on Linux to highlight the file using a properly encoded file URI.
		// dbus-send splits array:string:... on commas, so fall back to xdg-open if the URI has a comma.
		fileURI := (&url.URL{Scheme: "file", Path: absPath}).String()
		if !strings.Contains(fileURI, ",") {
			err := exec.Command("dbus-send", "--session", "--print-reply", "--dest=org.freedesktop.FileManager1", "--type=method_call", "/org/freedesktop/FileManager1", "org.freedesktop.FileManager1.ShowItems", "array:string:"+fileURI, "string:").Run()
			if err == nil {
				return nil
			}
		}
		// Fallback: open parent directory
		return exec.Command("xdg-open", filepath.Dir(absPath)).Start()
	}
}

func (a *App) StartSync() error {
	a.syncMu.Lock()
	if a.cancelFn != nil {
		a.syncMu.Unlock()
		return fmt.Errorf("sync is already running")
	}
	if a.opBusy {
		a.syncMu.Unlock()
		return fmt.Errorf("cannot start sync while configuration or reset is in progress")
	}

	parentCtx := a.ctx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	a.syncCtx, a.cancelFn = context.WithCancel(parentCtx)
	syncCtx := a.syncCtx
	a.syncWg.Add(1)
	a.syncMu.Unlock()

	defer func() {
		a.syncMu.Lock()
		a.cancelFn = nil
		a.syncCtx = nil
		a.syncMu.Unlock()
		a.syncWg.Done()
	}()

	cfgPath := getConfigPath()
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}

	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("invalid config: %w", err)
	}

	dbPath := getDBPath()
	db, authClient, err := a.acquireDBAndAuth(dbPath, cfg)
	if err != nil {
		return fmt.Errorf("open db: %w", err)
	}

	httpClient := authClient.AuthorizedClient(syncCtx)
	g := graph.NewClient(httpClient)

	if err := authClient.EnsureLogin(syncCtx); err != nil {
		return fmt.Errorf("login failed: %w", err)
	}

	// Tell frontend login is done
	a.emitEvent("loginSuccess")

	s := syncer.NewSyncer(cfg, db, g)

	s.OnSyncEvent = func(action, path string) {
		msg := fmt.Sprintf("[%s] %s", strings.ToUpper(action), path)
		a.emitEvent("syncEvent", msg)
	}

	// Send an event that sync started
	a.emitEvent("syncStarted")

	if err := s.SyncOnce(syncCtx); err != nil {
		if syncCtx.Err() != nil {
			return fmt.Errorf("sync cancelled")
		}
		return fmt.Errorf("sync error: %w", err)
	}

	a.emitEvent("syncCompleted")
	return nil
}

func (a *App) StopSync() {
	a.syncMu.Lock()
	defer a.syncMu.Unlock()
	if a.cancelFn != nil {
		a.cancelFn()
	}
	for _, cancel := range a.remoteCancels {
		cancel()
	}
}

// GetStartOverPaths returns the absolute paths of the directories and files that will be permanently deleted.
func (a *App) GetStartOverPaths() []string {
	localPath, statePaths := a.startOverPaths()
	if localPath != "" {
		return append([]string{localPath}, statePaths...)
	}
	return statePaths
}

// startOverPaths snapshots all targets before deletion can change the workspace.
// Configuration is removed last so failures can still be retried.
func (a *App) startOverPaths() (string, []string) {
	var localPath string
	cfgPath := getConfigPath()

	cfg, err := config.Load(cfgPath)
	if err == nil && strings.TrimSpace(cfg.LocalPath) != "" {
		localPathAbs, err := filepath.Abs(cfg.LocalPath)
		if err == nil && !isDangerousPath(localPathAbs) {
			localPath = localPathAbs
		}
	}

	dbPath := filepath.Join(filepath.Dir(cfgPath), "driftsync.db")
	dbPathAbs, _ := filepath.Abs(dbPath)
	return localPath, []string{dbPathAbs, dbPathAbs + "-wal", dbPathAbs + "-shm", cfgPath}
}

// removeLocalData leaves state files and their ancestor directories in place.
// The returned directories are ordered from children to parents for removal
// after all local data and state files have been deleted successfully.
func removeLocalData(path string, statePaths []string) ([]string, error) {
	containsState := false
	for _, statePath := range statePaths {
		if samePath(path, statePath) {
			return nil, nil
		}
		rel, err := filepath.Rel(path, statePath)
		if err == nil && !filepath.IsAbs(rel) && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			containsState = true
		}
	}
	if !containsState {
		return nil, os.RemoveAll(path)
	}
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, os.RemoveAll(path)
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}
	var dirs []string
	for _, entry := range entries {
		childDirs, err := removeLocalData(filepath.Join(path, entry.Name()), statePaths)
		if err != nil {
			return nil, err
		}
		dirs = append(dirs, childDirs...)
	}
	return append(dirs, path), nil
}

// StartOver wipes all user configuration, local files, and the database.
func (a *App) StartOver() error {
	a.syncMu.Lock()
	if a.opBusy {
		a.syncMu.Unlock()
		return fmt.Errorf("another configuration or reset operation is in progress")
	}
	a.opBusy = true
	a.syncMu.Unlock()
	defer func() {
		a.syncMu.Lock()
		a.opBusy = false
		a.syncMu.Unlock()
	}()

	a.StopSync()

	// Wait up to 5 seconds for any running sync/remote process to gracefully exit and release database/file handles
	done := make(chan struct{})
	go func() {
		a.syncWg.Wait()
		a.remoteWg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		return fmt.Errorf("timed out waiting for active sync to stop before StartOver")
	}

	a.closeSharedState()

	localPath, statePaths := a.startOverPaths()
	var remainingDirs []string
	if localPath != "" {
		var err error
		remainingDirs, err = removeLocalData(localPath, statePaths)
		if err != nil {
			return fmt.Errorf("failed to delete %s: %w", localPath, err)
		}
	}
	for _, p := range statePaths {
		if isDangerousPath(p) {
			continue
		}
		if err := os.RemoveAll(p); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("failed to delete %s: %w", p, err)
		}
	}
	for _, dir := range remainingDirs {
		if err := os.Remove(dir); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("failed to delete %s: %w", dir, err)
		}
	}

	return nil
}

// GetRemoteItems fetches the children (files and folders) of a remote directory.
// It handles authentication identically to StartSync.
func (a *App) GetRemoteItems(relPath string) ([]graph.DriveItem, error) {
	parentCtx := a.ctx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	a.syncMu.Lock()
	if a.opBusy {
		a.syncMu.Unlock()
		return nil, fmt.Errorf("cannot browse remote items while configuration or reset is in progress")
	}
	reqCtx, cancel := context.WithCancel(parentCtx)
	if a.remoteCancels == nil {
		a.remoteCancels = make(map[int]context.CancelFunc)
	}
	a.nextRemoteID++
	reqID := a.nextRemoteID
	a.remoteCancels[reqID] = cancel
	a.remoteWg.Add(1)
	a.syncMu.Unlock()
	defer func() {
		cancel()
		a.syncMu.Lock()
		delete(a.remoteCancels, reqID)
		a.syncMu.Unlock()
		a.remoteWg.Done()
	}()

	cfgPath := getConfigPath()
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return nil, fmt.Errorf("failed to load config: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid config: %w", err)
	}

	dbPath := getDBPath()
	_, authClient, err := a.acquireDBAndAuth(dbPath, cfg)
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}

	httpClient := authClient.AuthorizedClient(reqCtx)
	g := graph.NewClient(httpClient)

	if err := authClient.EnsureLogin(reqCtx); err != nil {
		return nil, fmt.Errorf("login failed: %w", err)
	}

	a.emitEvent("loginSuccess")

	items, err := g.ListChildren(reqCtx, relPath)
	if err != nil {
		return nil, fmt.Errorf("failed to list children: %w", err)
	}

	return items, nil
}
