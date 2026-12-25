package credentials

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/oauth"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestRefreshChatGPTCredentialsAdoptsRotatedCredentials(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	initial := &ChatGPTCredentials{
		AccessToken:  "old-access",
		RefreshToken: "old-refresh",
		ExpiresAt:    time.Now().Add(-time.Hour).Unix(),
		AccountID:    "account",
	}
	must.NoErr(t, SaveChatGPTCredentials(initial), "save initial credentials")

	first, err := GetChatGPTCredentials()
	must.NoErr(t, err, "load first credentials")
	second, err := GetChatGPTCredentials()
	must.NoErr(t, err, "load second credentials")

	oldRefresh := refreshChatGPTToken
	t.Cleanup(func() { refreshChatGPTToken = oldRefresh })
	var refreshTokens []string
	refreshChatGPTToken = func(refreshToken string) (*oauth.ChatGPTTokenResponse, error) {
		refreshTokens = append(refreshTokens, refreshToken)
		return &oauth.ChatGPTTokenResponse{
			AccessToken:  "new-access",
			RefreshToken: "new-refresh",
			ExpiresIn:    3600,
		}, nil
	}

	must.NoErr(t, RefreshChatGPTCredentials(first), "refresh first credentials")
	must.NoErr(t, RefreshChatGPTCredentials(second), "refresh stale second credentials")

	if len(refreshTokens) != 1 || refreshTokens[0] != "old-refresh" {
		t.Fatalf("refresh calls = %v, want one exchange of old-refresh", refreshTokens)
	}
	if second.AccessToken != "new-access" || second.RefreshToken != "new-refresh" {
		t.Fatalf("stale credentials were not updated from disk: %+v", second)
	}
	stored, err := GetChatGPTCredentials()
	must.NoErr(t, err, "load stored credentials")
	if stored.AccessToken != "new-access" || stored.RefreshToken != "new-refresh" {
		t.Fatalf("stored credentials = %+v, want rotated credentials", stored)
	}
}

func TestClearChatGPTCredentialsIfRefreshTokenPreservesNewerCredentials(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	newer := &ChatGPTCredentials{
		AccessToken:  "new-access",
		RefreshToken: "new-refresh",
		ExpiresAt:    time.Now().Add(time.Hour).Unix(),
	}
	must.NoErr(t, SaveChatGPTCredentials(newer), "save credentials")

	credPath, err := getChatGPTCredentialsPath()
	must.NoErr(t, err, "get credentials path")
	must.NoErr(t, clearChatGPTCredentialsIfRefreshTokenAtPath(credPath, "stale-refresh"), "conditionally clear stale token")
	stored, err := GetChatGPTCredentials()
	must.NoErr(t, err, "newer credentials were removed")
	if stored.RefreshToken != "new-refresh" {
		t.Fatalf("stored refresh token = %q, want new-refresh", stored.RefreshToken)
	}

	must.NoErr(t, clearChatGPTCredentialsIfRefreshTokenAtPath(credPath, "new-refresh"), "conditionally clear current token")
	if ChatGPTCredentialsExist() {
		t.Fatal("matching credentials were not removed")
	}
}

func TestChatGPTCredentialsLockSerializesProcesses(t *testing.T) {
	if os.Getenv("TERM_LLM_CHATGPT_LOCK_HELPER") != "" {
		runChatGPTCredentialsLockHelper(t)
		return
	}

	configDir := t.TempDir()
	stateDir := t.TempDir()
	ready := filepath.Join(stateDir, "ready")
	release := filepath.Join(stateDir, "release")
	attempting := filepath.Join(stateDir, "attempting")
	acquired := filepath.Join(stateDir, "acquired")

	holder := chatGPTLockHelperCommand(configDir, "hold", ready, release, "")
	must.NoErr(t, holder.Start(), "start lock holder")
	t.Cleanup(func() {
		_ = os.WriteFile(release, nil, 0o600)
		if holder.Process != nil {
			_ = holder.Process.Kill()
		}
	})
	waitForTestFile(t, ready)

	contender := chatGPTLockHelperCommand(configDir, "acquire", attempting, "", acquired)
	must.NoErr(t, contender.Start(), "start lock contender")
	t.Cleanup(func() {
		if contender.Process != nil {
			_ = contender.Process.Kill()
		}
	})
	waitForTestFile(t, attempting)

	time.Sleep(100 * time.Millisecond)
	if _, err := os.Stat(acquired); err == nil {
		t.Fatal("second process acquired ChatGPT credential lock before release")
	} else if !os.IsNotExist(err) {
		t.Fatalf("stat contender state: %v", err)
	}

	must.NoErr(t, os.WriteFile(release, nil, 0o600), "release lock holder")
	must.NoErr(t, holder.Wait(), "lock holder failed")
	must.NoErr(t, contender.Wait(), "lock contender failed")
	waitForTestFile(t, acquired)
}

func chatGPTLockHelperCommand(configDir, action, ready, release, acquired string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], "-test.run=^TestChatGPTCredentialsLockSerializesProcesses$")
	cmd.Env = append(os.Environ(),
		"XDG_CONFIG_HOME="+configDir,
		"TERM_LLM_CHATGPT_LOCK_HELPER="+action,
		"TERM_LLM_CHATGPT_LOCK_READY="+ready,
		"TERM_LLM_CHATGPT_LOCK_RELEASE="+release,
		"TERM_LLM_CHATGPT_LOCK_ACQUIRED="+acquired,
	)
	return cmd
}

func runChatGPTCredentialsLockHelper(t *testing.T) {
	action := os.Getenv("TERM_LLM_CHATGPT_LOCK_HELPER")
	ready := os.Getenv("TERM_LLM_CHATGPT_LOCK_READY")
	release := os.Getenv("TERM_LLM_CHATGPT_LOCK_RELEASE")
	acquired := os.Getenv("TERM_LLM_CHATGPT_LOCK_ACQUIRED")

	if action == "acquire" {
		must.NoErr(t, os.WriteFile(ready, nil, 0o600), "signal lock attempt")
	}
	must.NoErr(t, withChatGPTCredentialsLock(func(string) error {
		if action == "acquire" {
			return os.WriteFile(acquired, nil, 0o600)
		}
		if err := os.WriteFile(ready, nil, 0o600); err != nil {
			return err
		}
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(release); err == nil {
				return nil
			} else if !os.IsNotExist(err) {
				return err
			}
			time.Sleep(time.Millisecond)
		}
		return os.ErrDeadlineExceeded
	}), "credential lock helper")
}

func waitForTestFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		} else if !os.IsNotExist(err) {
			t.Fatalf("stat %s: %v", path, err)
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", path)
}

func TestRefreshChatGPTCredentialsDoesNotHoldLockDuringNetwork(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	initial := &ChatGPTCredentials{AccessToken: "old", RefreshToken: "refresh", ExpiresAt: time.Now().Add(-time.Hour).Unix(), AccountID: "account"}
	must.NoErr(t, SaveChatGPTCredentials(initial))

	oldRefresh := refreshChatGPTToken
	t.Cleanup(func() { refreshChatGPTToken = oldRefresh })
	started := make(chan struct{})
	release := make(chan struct{})
	refreshChatGPTToken = func(string) (*oauth.ChatGPTTokenResponse, error) {
		close(started)
		<-release
		return &oauth.ChatGPTTokenResponse{AccessToken: "stale-result", RefreshToken: "rotated", ExpiresIn: 3600}, nil
	}

	refreshDone := make(chan error, 1)
	go func() {
		copy := *initial
		refreshDone <- RefreshChatGPTCredentials(&copy)
	}()
	<-started

	saveDone := make(chan error, 1)
	go func() {
		saveDone <- SaveChatGPTCredentials(&ChatGPTCredentials{AccessToken: "new-login", RefreshToken: "new-refresh", ExpiresAt: time.Now().Add(time.Hour).Unix(), AccountID: "account"})
	}()
	select {
	case err := <-saveDone:
		must.NoErr(t, err)
	case <-time.After(time.Second):
		t.Fatal("credential save waited for another session's OAuth request")
	}

	close(release)
	must.NoErr(t, <-refreshDone)
	stored, err := GetChatGPTCredentials()
	must.NoErr(t, err)
	if stored.AccessToken != "new-login" {
		t.Fatalf("stale refresh overwrote concurrent login: %+v", stored)
	}
}

func TestRefreshChatGPTCredentialsUsesDiskGenerationAsCASBaseline(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	disk := &ChatGPTCredentials{AccessToken: "disk-old", RefreshToken: "disk-refresh", ExpiresAt: time.Now().Add(-2 * time.Hour).Unix(), AccountID: "account"}
	must.NoErr(t, SaveChatGPTCredentials(disk))
	caller := &ChatGPTCredentials{AccessToken: "caller-newer", RefreshToken: "disk-refresh", ExpiresAt: time.Now().Add(-time.Hour).Unix(), AccountID: "account"}

	oldRefresh := refreshChatGPTToken
	t.Cleanup(func() { refreshChatGPTToken = oldRefresh })
	refreshChatGPTToken = func(token string) (*oauth.ChatGPTTokenResponse, error) {
		if token != "disk-refresh" {
			t.Fatalf("refresh token = %q, want disk generation", token)
		}
		return &oauth.ChatGPTTokenResponse{AccessToken: "fresh", RefreshToken: "rotated", ExpiresIn: 3600}, nil
	}
	must.NoErr(t, RefreshChatGPTCredentials(caller))
	if caller.AccessToken != "fresh" || caller.RefreshToken != "rotated" {
		t.Fatalf("caller credentials = %+v", caller)
	}
}

func TestRefreshRejectedChatGPTCredentials(t *testing.T) {
	unexpired := time.Now().Add(time.Hour).Unix()
	tests := []struct {
		name          string
		diskAccess    string
		wantExchanges int
		wantAccess    string
	}{
		{name: "stored token is the rejected one", diskAccess: "rejected", wantExchanges: 1, wantAccess: "fresh"},
		{name: "another caller already rotated", diskAccess: "rotated-elsewhere", wantExchanges: 0, wantAccess: "rotated-elsewhere"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			must.NoErr(t, SaveChatGPTCredentials(&ChatGPTCredentials{AccessToken: tt.diskAccess, RefreshToken: "refresh", ExpiresAt: unexpired, AccountID: "account"}))
			oldRefresh := refreshChatGPTToken
			t.Cleanup(func() { refreshChatGPTToken = oldRefresh })
			exchanges := 0
			refreshChatGPTToken = func(string) (*oauth.ChatGPTTokenResponse, error) {
				exchanges++
				return &oauth.ChatGPTTokenResponse{AccessToken: "fresh", RefreshToken: "new-refresh", ExpiresIn: 3600}, nil
			}

			caller := &ChatGPTCredentials{AccessToken: "rejected", RefreshToken: "refresh", ExpiresAt: unexpired, AccountID: "account"}
			must.NoErr(t, RefreshRejectedChatGPTCredentials(caller, "rejected"), "RefreshRejectedChatGPTCredentials")
			if exchanges != tt.wantExchanges || caller.AccessToken != tt.wantAccess {
				t.Fatalf("exchanges=%d access=%q, want %d and %q", exchanges, caller.AccessToken, tt.wantExchanges, tt.wantAccess)
			}
			stored, err := GetChatGPTCredentials()
			must.NoErr(t, err)
			if stored.AccessToken != tt.wantAccess {
				t.Fatalf("stored access = %q, want %q", stored.AccessToken, tt.wantAccess)
			}
		})
	}
}

func TestConcurrentChatGPTRefreshCoalescesExchanges(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	initial := &ChatGPTCredentials{AccessToken: "old", RefreshToken: "refresh", ExpiresAt: time.Now().Add(-time.Hour).Unix(), AccountID: "account"}
	must.NoErr(t, SaveChatGPTCredentials(initial))

	oldRefresh := refreshChatGPTToken
	t.Cleanup(func() { refreshChatGPTToken = oldRefresh })
	var calls atomic.Int32
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	refreshChatGPTToken = func(string) (*oauth.ChatGPTTokenResponse, error) {
		switch calls.Add(1) {
		case 1:
			close(firstStarted)
			<-releaseFirst
			return &oauth.ChatGPTTokenResponse{AccessToken: "fresh", RefreshToken: "rotated", ExpiresIn: 3600}, nil
		case 2:
			// Reject a duplicate immediately, before the winner can commit.
			return nil, oauth.ErrChatGPTRefreshTokenInvalid
		default:
			return nil, errors.New("unexpected refresh")
		}
	}

	a, b := *initial, *initial
	errA := make(chan error, 1)
	errB := make(chan error, 1)
	go func() { errA <- RefreshChatGPTCredentials(&a) }()
	<-firstStarted
	go func() { errB <- RefreshChatGPTCredentials(&b) }()
	select {
	case err := <-errB:
		t.Errorf("sibling returned before successful refresh was released: %v", err)
		errB <- err
	case <-time.After(150 * time.Millisecond):
	}
	close(releaseFirst)
	must.NoErr(t, <-errA)
	must.NoErr(t, <-errB, "sibling did not adopt committed refresh")
	if calls.Load() != 1 {
		t.Errorf("refresh calls = %d, want one exchange", calls.Load())
	}
	if a.AccessToken != "fresh" || a.RefreshToken != "rotated" {
		t.Fatalf("winner credentials = %+v", a)
	}
	if b.AccessToken != "fresh" || b.RefreshToken != "rotated" {
		t.Fatalf("sibling credentials = %+v", b)
	}
}

func TestChatGPTRefreshCoalescesProcesses(t *testing.T) {
	if role := os.Getenv("TERM_LLM_CHATGPT_REFRESH_HELPER"); role != "" {
		creds, err := GetChatGPTCredentials()
		must.NoErr(t, err)
		stateDir := os.Getenv("TERM_LLM_CHATGPT_REFRESH_STATE")
		oldRefresh := refreshChatGPTToken
		defer func() { refreshChatGPTToken = oldRefresh }()
		refreshChatGPTToken = func(string) (*oauth.ChatGPTTokenResponse, error) {
			if role != "holder" {
				return nil, oauth.ErrChatGPTRefreshTokenInvalid
			}
			if err := os.WriteFile(filepath.Join(stateDir, "started"), nil, 0600); err != nil {
				return nil, err
			}
			waitForTestFile(t, filepath.Join(stateDir, "release"))
			return &oauth.ChatGPTTokenResponse{AccessToken: "fresh", RefreshToken: "rotated", ExpiresIn: 3600}, nil
		}
		must.NoErr(t, os.WriteFile(filepath.Join(stateDir, role+"-attempting"), nil, 0600))
		must.NoErr(t, RefreshChatGPTCredentials(creds))
		if creds.AccessToken != "fresh" || creds.RefreshToken != "rotated" {
			t.Fatalf("credentials = %+v, want rotated credentials", creds)
		}
		return
	}

	configDir, stateDir := t.TempDir(), t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configDir)
	must.NoErr(t, SaveChatGPTCredentials(&ChatGPTCredentials{
		AccessToken: "old", RefreshToken: "refresh", ExpiresAt: time.Now().Add(-time.Hour).Unix(),
	}))
	start := func(role string) <-chan error {
		t.Helper()
		cmd := exec.Command(os.Args[0], "-test.run=^TestChatGPTRefreshCoalescesProcesses$", "-test.timeout=15s")
		cmd.Env = append(os.Environ(),
			"TERM_LLM_CHATGPT_REFRESH_HELPER="+role,
			"TERM_LLM_CHATGPT_REFRESH_STATE="+stateDir,
		)
		var output bytes.Buffer
		cmd.Stdout, cmd.Stderr = &output, &output
		must.NoErr(t, cmd.Start())
		t.Cleanup(func() { _ = cmd.Process.Kill() })
		done := make(chan error, 1)
		go func() {
			err := cmd.Wait()
			if err != nil {
				err = fmt.Errorf("%s: %w\n%s", role, err, output.String())
			}
			done <- err
		}()
		return done
	}
	holder := start("holder")
	waitForTestFile(t, filepath.Join(stateDir, "started"))
	contender := start("contender")
	waitForTestFile(t, filepath.Join(stateDir, "contender-attempting"))
	select {
	case err := <-contender:
		t.Fatalf("contender returned before refresh commit: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	must.NoErr(t, os.WriteFile(filepath.Join(stateDir, "release"), nil, 0600))
	for _, done := range []<-chan error{holder, contender} {
		must.NoErr(t, <-done)
	}
}
