package main

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/xiaochun-z/driftsync/internal/config"
	"github.com/xiaochun-z/driftsync/internal/store"
)

func TestRemoveLocalDataPreservesState(t *testing.T) {
	for _, layout := range []string{"separate", "same", "nested"} {
		t.Run(layout, func(t *testing.T) {
			base := t.TempDir()
			root := filepath.Join(base, "sync")
			workspace := root
			switch layout {
			case "separate":
				workspace = filepath.Join(base, "sync-workspace")
			case "nested":
				workspace = filepath.Join(root, "a", "b")
			}
			for _, dir := range []string{root, workspace} {
				if err := os.MkdirAll(dir, 0700); err != nil {
					t.Fatal(err)
				}
			}
			var statePaths []string
			for _, name := range []string{"config.yaml", "driftsync.db", "driftsync.db-wal", "driftsync.db-shm"} {
				path := filepath.Join(workspace, name)
				if err := os.WriteFile(path, []byte(name), 0600); err != nil {
					t.Fatal(err)
				}
				statePaths = append(statePaths, path)
			}
			dataPath := filepath.Join(root, "local.txt")
			if err := os.WriteFile(dataPath, []byte("local data"), 0600); err != nil {
				t.Fatal(err)
			}
			dirs, err := removeLocalData(root, statePaths)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(dataPath); !os.IsNotExist(err) {
				t.Fatalf("local data remains after cleanup: %v", err)
			}
			for _, path := range statePaths {
				data, err := os.ReadFile(path)
				if err != nil || string(data) != filepath.Base(path) {
					t.Fatalf("state file %q was changed: %q, %v", path, data, err)
				}
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			for _, dir := range dirs {
				if err := os.Remove(dir); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := os.Stat(root); !os.IsNotExist(err) {
				t.Fatalf("sync root remains after cleanup: %v", err)
			}
		})
	}
}

func TestStartOverPreservesStateOnLocalDeleteFailure(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows prevents deleting an open file")
	}
	for _, layout := range []string{"separate", "same", "nested", "nested locked file"} {
		t.Run(layout, func(t *testing.T) {
			testStartOverRetry(t, layout)
		})
	}
}

func testStartOverRetry(t *testing.T, layout string) {
	sandbox := t.TempDir()
	home := filepath.Join(sandbox, "home")
	if err := os.MkdirAll(home, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("USERPROFILE", home)
	t.Setenv("APPDATA", filepath.Join(sandbox, "appdata"))
	t.Setenv("DRIFTSYNC_LOCAL_PATH", "")

	root := filepath.Join(sandbox, "sync")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	a := NewApp()
	workspace := root
	if strings.HasPrefix(layout, "nested") {
		workspace = filepath.Join(root, "aaa-workspace")
		if err := os.MkdirAll(workspace, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if layout != "separate" {
		if err := a.SetWorkspaceLocation(workspace); err != nil {
			t.Fatal(err)
		}
	}
	cfgPath := getConfigPath()
	dbPath := getDBPath()
	if err := (&config.Config{LocalPath: root}).Save(cfgPath); err != nil {
		t.Fatal(err)
	}
	configBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	state := map[string]string{cfgPath: string(configBytes)}
	for _, path := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
		state[path] = "state to preserve"
		if err := os.WriteFile(path, []byte(state[path]), 0600); err != nil {
			t.Fatal(err)
		}
	}
	filePath := filepath.Join(root, "locked.txt")
	if layout == "nested locked file" {
		filePath = filepath.Join(workspace, "locked.txt")
	}
	if err := os.WriteFile(filePath, []byte("local file"), 0600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(filePath)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()

	if err := a.StartOver(); err == nil || !strings.Contains(err.Error(), root) {
		t.Fatalf("expected deletion error for %q, got %v", root, err)
	}
	for path, want := range state {
		got, err := os.ReadFile(path)
		if err != nil || string(got) != want {
			t.Fatalf("failed reset must preserve %q: got %q, err %v", path, got, err)
		}
	}

	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if err := a.StartOver(); err != nil {
		t.Fatalf("retry after releasing file: %v", err)
	}
	for _, path := range []string{root, cfgPath, dbPath, dbPath + "-wal", dbPath + "-shm"} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("retry must delete %q, stat error: %v", path, err)
		}
	}
}

func TestIsDangerousPathWindowsCaseVariants(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows case-insensitive paths")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{home, wd} {
		for _, variant := range []string{strings.ToLower(path), strings.ToUpper(path)} {
			if !isDangerousPath(variant) {
				t.Errorf("protected path %q bypassed guard as %q", path, variant)
			}
		}
	}
}

func TestIsDangerousPath(t *testing.T) {
	// Empty or relative root-ish
	if !isDangerousPath("") {
		t.Error("expected empty string to be dangerous")
	}
	if !isDangerousPath(".") {
		t.Error("expected '.' to be dangerous")
	}
	if !isDangerousPath("/") {
		t.Error("expected '/' to be dangerous")
	}

	// Current working directory
	wd, err := os.Getwd()
	if err == nil {
		if !isDangerousPath(wd) {
			t.Errorf("expected working directory %q to be dangerous", wd)
		}
	}

	// Home directory
	home, err := os.UserHomeDir()
	if err == nil && home != "" {
		if !isDangerousPath(home) {
			t.Errorf("expected home directory %q to be dangerous", home)
		}
	}

	// System root directory
	if !isDangerousPath("C:\\Windows") && !isDangerousPath("/usr") {
		t.Error("expected system directories to be dangerous")
	}

	// Normal sync folder
	safePath := filepath.Join(os.TempDir(), "driftsync-test-safe-dir-xyz")
	if isDangerousPath(safePath) {
		t.Errorf("expected normal temp subfolder %q to be safe", safePath)
	}
}

func TestLocateFile_RejectsUnsupportedTarget(t *testing.T) {
	a := NewApp()
	if err := a.LocateFile("/etc/passwd"); err == nil {
		t.Fatal("expected LocateFile to reject unsupported path")
	}
	if err := a.LocateFile("../secret.txt"); err == nil {
		t.Fatal("expected LocateFile to reject relative path")
	}
}

func TestSaveConfig_RejectsWhileSyncRunning(t *testing.T) {
	a := NewApp()
	a.cancelFn = func() {}
	defer func() { a.cancelFn = nil }()

	err := a.SaveConfig(&config.Config{
		Tenant:    "consumers",
		ClientID:  "abc",
		LocalPath: t.TempDir(),
	})
	if err == nil || !strings.Contains(err.Error(), "while sync is running") {
		t.Fatalf("expected error while sync is running, got %v", err)
	}
}

func TestSyncRulesKey_NilEqualsEmpty(t *testing.T) {
	if syncRulesKey(nil) != syncRulesKey(&config.SelectiveYAML{}) {
		t.Fatalf("nil and empty SelectiveYAML should produce identical keys: %q vs %q",
			syncRulesKey(nil), syncRulesKey(&config.SelectiveYAML{}))
	}
	if syncRulesKey(nil) == syncRulesKey(&config.SelectiveYAML{Exclude: []string{"/a"}}) {
		t.Fatal("non-empty exclude rule should differ from nil")
	}
}

func TestOpenDirectoryRejectsRegularFileAndUNC(t *testing.T) {
	a := NewApp()
	filePath := filepath.Join(t.TempDir(), "payload.exe")
	if err := os.WriteFile(filePath, []byte("not a dir"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := a.OpenDirectory(filePath); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("expected OpenDirectory to reject regular file, got %v", err)
	}
	if runtime.GOOS == "windows" {
		if err := a.OpenDirectory(`\\attacker\share\folder`); err == nil || !strings.Contains(err.Error(), "UNC") {
			t.Fatalf("expected OpenDirectory to reject UNC path on Windows, got %v", err)
		}
	}
}

func TestGetConfigPreservesCorruptConfigFile(t *testing.T) {
	sandbox := t.TempDir()
	home := filepath.Join(sandbox, "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	t.Setenv("APPDATA", filepath.Join(sandbox, "appdata"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(sandbox, "xdg"))

	ws := filepath.Join(sandbox, "ws")
	if err := os.MkdirAll(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	a := NewApp()
	if err := a.SetWorkspaceLocation(ws); err != nil {
		t.Fatal(err)
	}
	cfgPath := getConfigPath()
	broken := "tenant: consumers\n  bad_indent: [unclosed\n"
	if err := os.WriteFile(cfgPath, []byte(broken), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := a.GetConfig(); err == nil {
		t.Fatal("expected GetConfig to return error on corrupt YAML")
	}
	got, err := os.ReadFile(cfgPath)
	if err != nil || string(got) != broken {
		t.Fatalf("GetConfig overwrote corrupt config.yaml: got %q, err %v", string(got), err)
	}
}

func TestSaveConfigRejectsNilAndOpBusy(t *testing.T) {
	a := NewApp()
	if err := a.SaveConfig(nil); err == nil {
		t.Fatal("expected SaveConfig(nil) to fail")
	}
	a.opBusy = true
	defer func() { a.opBusy = false }()
	err := a.SaveConfig(&config.Config{
		Tenant:    "consumers",
		ClientID:  "abc",
		LocalPath: t.TempDir(),
	})
	if err == nil || !strings.Contains(err.Error(), "in progress") {
		t.Fatalf("expected opBusy rejection, got %v", err)
	}
}

func TestAcquireDBAndAuthReusesSingleInstance(t *testing.T) {
	a := NewApp()
	defer a.closeSharedState()
	dbPath := filepath.Join(t.TempDir(), "state.db")
	cfg := &config.Config{Tenant: "consumers", ClientID: "client-1"}

	db1, auth1, err := a.acquireDBAndAuth(dbPath, cfg)
	if err != nil {
		t.Fatal(err)
	}
	db2, auth2, err := a.acquireDBAndAuth(dbPath, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if db1 != db2 {
		t.Fatal("expected shared *sql.DB instance to be reused")
	}
	if auth1 != auth2 {
		t.Fatal("expected shared *auth.DeviceCodeClient instance to be reused")
	}
}

func TestSaveConfigResetsTokensAndDeltaOnAuthChange(t *testing.T) {
	sandbox := t.TempDir()
	home := filepath.Join(sandbox, "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	t.Setenv("APPDATA", filepath.Join(sandbox, "appdata"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(sandbox, "xdg"))

	ws := filepath.Join(sandbox, "ws")
	if err := os.MkdirAll(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	a := NewApp()
	defer a.closeSharedState()
	if err := a.SetWorkspaceLocation(ws); err != nil {
		t.Fatal(err)
	}

	syncDir := filepath.Join(sandbox, "sync")
	initial := &config.Config{Tenant: "consumers", ClientID: "client-1", LocalPath: syncDir}
	if err := initial.Save(getConfigPath()); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	db, err := a.acquireDB(getDBPath())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetMeta(ctx, db, "delta_link", "https://graph.microsoft.com/v1.0/delta-old"); err != nil {
		t.Fatal(err)
	}
	if err := store.NewTokenStore(db).Save(ctx, &store.Tokens{
		AccessToken: "old-a", RefreshToken: "old-r", ExpiresAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	// Change Tenant -> must clear both delta_link and stored OAuth tokens.
	updated := &config.Config{Tenant: "organizations", ClientID: "client-1", LocalPath: syncDir}
	if err := a.SaveConfig(updated); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	if link, err := store.GetMeta(ctx, db, "delta_link"); err != nil || link != "" {
		t.Fatalf("expected delta_link to be cleared, got %q %v", link, err)
	}
	if _, err := store.NewTokenStore(db).Load(ctx); err == nil {
		t.Fatal("expected stored OAuth tokens to be cleared when Tenant changed")
	}
}

func TestSaveConfigAuthChangeCancelsInFlightRemote(t *testing.T) {
	sandbox := t.TempDir()
	home := filepath.Join(sandbox, "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	t.Setenv("APPDATA", filepath.Join(sandbox, "appdata"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(sandbox, "xdg"))

	ws := filepath.Join(sandbox, "ws")
	if err := os.MkdirAll(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	a := NewApp()
	defer a.closeSharedState()
	if err := a.SetWorkspaceLocation(ws); err != nil {
		t.Fatal(err)
	}

	syncDir := filepath.Join(sandbox, "sync")
	initial := &config.Config{Tenant: "consumers", ClientID: "client-1", LocalPath: syncDir}
	if err := initial.Save(getConfigPath()); err != nil {
		t.Fatal(err)
	}

	// Simulate an in-flight GetRemoteItems request.
	reqCtx, cancel := context.WithCancel(context.Background())
	cancelled := make(chan struct{})
	a.syncMu.Lock()
	a.remoteCancels = map[int]context.CancelFunc{1: cancel}
	a.remoteWg.Add(1)
	a.syncMu.Unlock()
	go func() {
		defer a.remoteWg.Done()
		<-reqCtx.Done()
		close(cancelled)
	}()

	updated := &config.Config{Tenant: "organizations", ClientID: "client-1", LocalPath: syncDir}
	if err := a.SaveConfig(updated); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	select {
	case <-cancelled:
	default:
		t.Fatal("expected SaveConfig auth change to cancel and wait for in-flight remote request")
	}
}

func TestSetWorkspaceLocationCancelsRemoteAndClosesSharedDB(t *testing.T) {
	sandbox := t.TempDir()
	home := filepath.Join(sandbox, "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	t.Setenv("APPDATA", filepath.Join(sandbox, "appdata"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(sandbox, "xdg"))

	ws1 := filepath.Join(sandbox, "ws1")
	ws2 := filepath.Join(sandbox, "ws2")
	for _, dir := range []string{ws1, ws2} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	a := NewApp()
	defer a.closeSharedState()
	if _, err := a.acquireDB(filepath.Join(ws1, "driftsync.db")); err != nil {
		t.Fatal(err)
	}

	reqCtx, cancel := context.WithCancel(context.Background())
	cancelled := make(chan struct{})
	a.syncMu.Lock()
	a.remoteCancels = map[int]context.CancelFunc{1: cancel}
	a.remoteWg.Add(1)
	a.syncMu.Unlock()
	go func() {
		defer a.remoteWg.Done()
		<-reqCtx.Done()
		close(cancelled)
	}()

	if err := a.SetWorkspaceLocation(ws2); err != nil {
		t.Fatalf("SetWorkspaceLocation: %v", err)
	}
	select {
	case <-cancelled:
	default:
		t.Fatal("expected SetWorkspaceLocation to cancel and wait for in-flight remote request")
	}
	a.stateMu.Lock()
	dbNil := a.sharedDB == nil
	a.stateMu.Unlock()
	if !dbNil {
		t.Fatal("expected SetWorkspaceLocation to close sharedDB")
	}
}
