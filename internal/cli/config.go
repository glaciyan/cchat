package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/glaciyan/cchat/internal/api"
	"github.com/glaciyan/cchat/internal/helper"
)

// Config is ~/.config/cchat/config.json. Without it cchat is off and its hooks do nothing.
type Config struct {
	Server  string `json:"server"`
	Token   string `json:"token"`
	Machine string `json:"machine,omitempty"`
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func home(sub string) string {
	h, _ := os.UserHomeDir()
	return filepath.Join(h, sub)
}

func configFile() string {
	return filepath.Join(env("CCHAT_CONFIG_DIR", filepath.Join(env("XDG_CONFIG_HOME", home(".config")), "cchat")), "config.json")
}

func stateDir() string {
	return env("CCHAT_STATE_DIR", filepath.Join(env("XDG_STATE_HOME", home(".local/state")), "cchat"))
}

func loadConfig() (c Config, err error) {
	b, err := os.ReadFile(configFile())
	if errors.Is(err, os.ErrNotExist) {
		return c, fmt.Errorf("cchat is not set up on this machine: %s is missing", configFile())
	}
	if err == nil {
		err = json.Unmarshal(b, &c)
	}
	if err != nil {
		return c, fmt.Errorf("%s: %w", configFile(), err)
	}
	if c.Server == "" {
		return c, fmt.Errorf("%s: \"server\" is missing", configFile())
	}
	if c.Machine == "" {
		c.Machine, _ = os.Hostname()
	}
	return c, nil
}

func socket() string { return filepath.Join(stateDir(), "helper.sock") }

func helperClient() *api.Client {
	return &api.Client{Base: "http://helper", HTTP: &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket())
		}}}}
}

// connect returns a client for this machine's helper, starting it if needed.
func connect() (*api.Client, error) {
	if _, err := loadConfig(); err != nil {
		return nil, err
	}
	up := func() bool {
		c, err := net.Dial("unix", socket())
		if err == nil {
			c.Close()
		}
		return err == nil
	}
	if up() {
		return helperClient(), nil
	}
	if err := os.MkdirAll(stateDir(), 0o700); err != nil {
		return nil, err
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	logf, err := os.OpenFile(filepath.Join(stateDir(), "helper.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	defer logf.Close()
	cmd := exec.Command(exe, "helper")
	cmd.Stdout, cmd.Stderr, cmd.Dir = logf, logf, "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // outlive the session that started it
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	go cmd.Wait()
	for range 60 {
		if up() {
			return helperClient(), nil
		}
		time.Sleep(25 * time.Millisecond)
	}
	return nil, fmt.Errorf("the cchat helper did not start, see %s", logf.Name())
}

func runHelper() error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(stateDir(), 0o700); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(stateDir(), "helper.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return nil // another helper won the race
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	h := helper.New(cfg.Machine, stateDir(), &api.Client{Base: cfg.Server, Token: cfg.Token, HTTP: &http.Client{}})
	h.OpenIssues = func(project string) ([]api.Issue, error) {
		if !onGitHub(project) {
			return nil, errors.New("not on GitHub")
		}
		return openIssues(project)
	}
	return h.Serve(ctx, socket())
}
