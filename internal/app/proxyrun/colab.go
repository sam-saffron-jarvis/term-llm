package proxyrun

import (
	"bufio"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/fileprivacy"
	"github.com/term-llm/term-llm/internal/proxyclient"
)

//go:embed colab_adapter.py
var colabAdapterScript []byte

const (
	EnvColabProxyURL       = "TERM_LLM_COLAB_PROXY_URL"
	EnvColabProxyToken     = "TERM_LLM_COLAB_PROXY_TOKEN"
	EnvColabProxyTokenFile = "TERM_LLM_COLAB_PROXY_TOKEN_FILE"
)

// ColabOptions configures one proxied google-colab-cli invocation.
type ColabOptions struct {
	URL       string
	Token     string
	TokenFile string
	Command   string
	Args      []string
	In        io.Reader
	Out, Err  io.Writer
	Env       []string
	StateDir  string
}

var colabStrippedEnv = map[string]bool{
	EnvColabProxyURL: true, EnvColabProxyToken: true, EnvColabProxyTokenFile: true,
	"HOME": true, "USERPROFILE": true, "COLAB_CLI_PUBLIC_API": true, "TERM_LLM_PROXY_ADMIN_TOKEN": true,
	"GOOGLE_APPLICATION_CREDENTIALS": true, "GOOGLE_CLOUD_PROJECT": true,
	"CLOUDSDK_AUTH_ACCESS_TOKEN": true, "CLOUDSDK_CONFIG": true,
	"GCE_METADATA_HOST": true, "GCE_METADATA_ROOT": true, "GCE_METADATA_IP": true,
}

// RunColab launches installed google-colab-cli (0.7.4 / 0.8.1) under isolated
// Python (-I) with the narrow control-only proxy adapter. The scoped token is
// passed via a private 0600 file inside a 0700 temp dir (never in argv or env).
func RunColab(ctx context.Context, opts ColabOptions) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ValidateColabArgs(opts.Args); err != nil {
		return err
	}
	root, token, err := resolveColabConnection(opts)
	if err != nil {
		return err
	}
	pythonBin, err := resolveColabPython(opts.Command)
	if err != nil {
		return err
	}
	stateDir := strings.TrimSpace(opts.StateDir)
	if stateDir == "" {
		if stateDir, err = proxyclient.ColabStateDir(root); err != nil {
			return fmt.Errorf("prepare Colab state directory: %w", err)
		}
	}
	tmpDir, err := os.MkdirTemp("", "term-llm-colab-*")
	if err != nil {
		return errors.New("could not create temporary Colab adapter directory")
	}
	defer os.RemoveAll(tmpDir)
	if err := os.Chmod(tmpDir, fileprivacy.DirMode); err != nil {
		return errors.New("could not protect temporary Colab adapter directory")
	}
	adapterPath := filepath.Join(tmpDir, "colab_adapter.py")
	tokenPath := filepath.Join(tmpDir, "token")
	if err := os.WriteFile(adapterPath, colabAdapterScript, fileprivacy.FileMode); err != nil {
		return errors.New("could not write Colab proxy adapter")
	}
	if err := os.WriteFile(tokenPath, []byte(token+"\n"), fileprivacy.FileMode); err != nil {
		return errors.New("could not write Colab proxy token file")
	}

	baseEnv := opts.Env
	if baseEnv == nil {
		baseEnv = os.Environ()
	}
	env := buildColabEnv(baseEnv, root, tokenPath, stateDir, token)
	args := make([]string, 0, len(opts.Args)+3)
	args = append(args, "-I", adapterPath, "--")
	args = append(args, opts.Args...)

	in, out, errOut := opts.In, opts.Out, opts.Err
	if in == nil {
		in = os.Stdin
	}
	if out == nil {
		out = os.Stdout
	}
	if errOut == nil {
		errOut = os.Stderr
	}
	cmd := exec.CommandContext(ctx, pythonBin, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, out, errOut
	cmd.Env = env
	cmd.WaitDelay = childWaitDelay
	return runNativeCommand(ctx, cmd, "colab")
}

// Only expose commands that use the injected session. In particular, ssh
// spawns a fresh unproxied CLI and logout would touch cached credentials.
func ValidateColabArgs(args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "usage", "sessions", "status", "new", "exec", "run", "stop", "restart-kernel", "ls", "upload", "download", "rm", "install", "repl", "console", "edit", "version", "help", "-h", "--help":
			return nil
		}
	}
	return errors.New("Colab command or global option disabled behind proxy; try usage, sessions, new, exec or stop")
}

func resolveColabConnection(opts ColabOptions) (string, string, error) {
	rawURL := strings.TrimSpace(opts.URL)
	if rawURL == "" {
		rawURL = strings.TrimSpace(os.Getenv(EnvColabProxyURL))
	}
	if rawURL == "" {
		return "", "", fmt.Errorf("Colab proxy run requires --url or %s; direct Google login is disabled", EnvColabProxyURL)
	}
	resolvedURL, err := config.ResolveProxySRV(rawURL)
	if err != nil {
		return "", "", fmt.Errorf("resolve Colab proxy URL: %w", err)
	}
	root, err := proxyclient.ValidateColabProxyURL(resolvedURL)
	if err != nil {
		return "", "", err
	}
	token, err := resolveColabToken(opts)
	if err != nil {
		return "", "", err
	}
	if err := proxyclient.ValidateColabProxyToken(token); err != nil {
		return "", "", err
	}
	return root, token, nil
}

func resolveColabToken(opts ColabOptions) (string, error) {
	tokenFile := strings.TrimSpace(opts.TokenFile)
	if tokenFile == "" && strings.TrimSpace(opts.Token) == "" {
		tokenFile = strings.TrimSpace(os.Getenv(EnvColabProxyTokenFile))
	}
	if tokenFile != "" {
		if strings.TrimSpace(opts.Token) != "" {
			return "", errors.New("pass either --token-file or --token, not both")
		}
		return readPrivateTokenFile(tokenFile)
	}
	if strings.TrimSpace(opts.Token) != "" {
		resolved, err := config.Cred(opts.Token).Resolve()
		if err != nil || strings.TrimSpace(resolved) == "" {
			return "", errors.New("Colab proxy token could not be resolved; check --token reference")
		}
		return strings.TrimSpace(resolved), nil
	}
	if envTok := strings.TrimSpace(os.Getenv(EnvColabProxyToken)); envTok != "" {
		return envTok, nil
	}
	return "", fmt.Errorf("Colab proxy run requires --token-file, %s, %s, or --token; direct Google login is disabled", EnvColabProxyTokenFile, EnvColabProxyToken)
}

func readPrivateTokenFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", errors.New("cannot open Colab proxy token file")
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || fileprivacy.CheckFile(st) != nil || st.Size() > 16<<10 {
		return "", errors.New("Colab proxy token file must be a private regular file (0600, <= 16 KiB)")
	}
	data, err := io.ReadAll(io.LimitReader(f, (16<<10)+1))
	if err != nil || len(data) > 16<<10 {
		return "", errors.New("cannot read Colab proxy token file")
	}
	tok := strings.TrimSpace(string(data))
	if tok == "" {
		return "", errors.New("Colab proxy token file is empty")
	}
	return tok, nil
}

func buildColabEnv(base []string, root, tokenPath, stateDir, token string) []string {
	env := make([]string, 0, len(base)+3)
	for _, entry := range base {
		key, _, ok := strings.Cut(entry, "=")
		if !ok || colabStrippedEnv[strings.ToUpper(key)] || strings.Contains(entry, token) {
			continue
		}
		env = append(env, entry)
	}
	return append(env,
		EnvColabProxyURL+"="+root,
		EnvColabProxyTokenFile+"="+tokenPath,
		"HOME="+stateDir, "USERPROFILE="+stateDir, "COLAB_CLI_PUBLIC_API=false",
	)
}

func resolveColabPython(command string) (string, error) {
	cmd := strings.TrimSpace(command)
	if cmd == "" {
		cmd = "colab"
	}
	located, err := exec.LookPath(cmd)
	if err != nil {
		return "", fmt.Errorf("locate %s: %w (install google-colab-cli first)", cmd, err)
	}
	abs, err := filepath.Abs(located)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", cmd, err)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		abs = resolved
	}
	if py, ok := parsePythonShebang(abs); ok {
		return py, nil
	}
	if strings.HasPrefix(strings.ToLower(filepath.Base(abs)), "python") {
		return abs, nil
	}
	for _, name := range []string{"python", "python3"} {
		candidate := filepath.Join(filepath.Dir(abs), name)
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("could not determine Python interpreter for %s", cmd)
}

func parsePythonShebang(path string) (string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	r := bufio.NewReader(io.LimitReader(f, 4096))
	line1, err := r.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) || !strings.HasPrefix(line1, "#!") {
		return "", false
	}
	fields := strings.Fields(strings.TrimPrefix(line1, "#!"))
	if len(fields) == 0 {
		return "", false
	}
	if filepath.Base(fields[0]) == "sh" {
		line2, _ := r.ReadString('\n')
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line2), "'''exec' '"); ok {
			if end := strings.IndexByte(rest, '\''); end > 0 {
				return rest[:end], true
			}
		}
		return "", false
	}
	if filepath.Base(fields[0]) == "env" {
		for _, arg := range fields[1:] {
			if !strings.HasPrefix(arg, "-") {
				found, err := exec.LookPath(arg)
				return found, err == nil
			}
		}
		return "", false
	}
	return fields[0], true
}
