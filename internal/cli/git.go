package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/glaciyan/cchat/internal/api"
)

func run(dir string, timeout time.Duration, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	if ee, ok := err.(*exec.ExitError); ok && len(ee.Stderr) > 0 {
		err = fmt.Errorf("%s", strings.TrimSpace(string(ee.Stderr)))
	}
	return strings.TrimSpace(string(out)), err
}

func git(dir string, args ...string) string {
	out, _ := run(dir, 3*time.Second, "git", args...)
	return out
}

var remotePattern = regexp.MustCompile(`^(?:(?:https?|ssh|git)://)?(?:[^/@]+@)?([a-zA-Z0-9.-]+\.[a-z]+)(?::\d+)?[:/](.+?)(?:\.git)?/?$`)

// projectFromRemote turns any spelling of a remote into one name, so clones on
// different machines agree. GitHub repos are "owner/repo".
func projectFromRemote(remote string) string {
	m := remotePattern.FindStringSubmatch(remote)
	if m == nil {
		return ""
	}
	host, path := strings.ToLower(m[1]), strings.ToLower(strings.Trim(m[2], "/"))
	if host == "github.com" {
		return path
	}
	return host + "/" + path
}

// projectOf names the project of a directory. Worktrees share their repo's
// name. Without a usable remote, the name is local to this machine.
func projectOf(dir, machine string) string {
	if p := projectFromRemote(git(dir, "remote", "get-url", "origin")); p != "" {
		return p
	}
	root := dir
	if common := git(dir, "rev-parse", "--path-format=absolute", "--git-common-dir"); common != "" {
		root = strings.TrimSuffix(common, "/.git")
	}
	return "local:" + machine + "/" + filepath.Base(root)
}

func onGitHub(project string) bool {
	return !strings.HasPrefix(project, "local:") && strings.Count(project, "/") == 1
}

func fetchIssue(project, number string) (i api.Issue, err error) {
	out, err := run("", 10*time.Second, "gh", "issue", "view", number, "-R", project, "--json", "number,title,state,url")
	if err == nil {
		err = json.Unmarshal([]byte(out), &i)
	}
	return i, err
}

func openIssues(project string) (is []api.Issue, err error) {
	out, err := run("", 10*time.Second, "gh", "issue", "list", "-R", project, "--state", "open", "--limit", "1000", "--json", "number,title,state,url")
	if err == nil {
		err = json.Unmarshal([]byte(out), &is)
	}
	return is, err
}

// ownRepo reports whether the gh login owns the project's repo.
func ownRepo(project string) (bool, error) {
	login, err := run("", 10*time.Second, "gh", "api", "user", "--jq", ".login")
	if err != nil {
		return false, fmt.Errorf("can't ask gh who is logged in: %w", err)
	}
	owner, _, _ := strings.Cut(project, "/")
	return strings.EqualFold(login, owner), nil
}

// codeLine says in one line which code a result came from, so it can be found again.
func codeLine(dir, machine string) string {
	at := git(dir, "log", "-1", "--format=%h")
	if at == "" {
		return ""
	}
	s := fmt.Sprintf("Code: branch %s at %s on %s", git(dir, "rev-parse", "--abbrev-ref", "HEAD"), at, machine)
	if dirty := git(dir, "status", "--porcelain"); dirty != "" {
		s += fmt.Sprintf(", plus %d uncommitted path(s)", strings.Count(dirty, "\n")+1)
	}
	return s
}

// codeState describes where the work is, for handoffs.
func codeState(dir, machine string) string {
	branch := git(dir, "rev-parse", "--abbrev-ref", "HEAD")
	if branch == "" {
		return fmt.Sprintf("machine %s, %s (not a git repo, or no commits)", machine, dir)
	}
	s := fmt.Sprintf("machine %s, %s\nbranch %s at %s", machine, git(dir, "rev-parse", "--show-toplevel"), branch, git(dir, "log", "-1", "--format=%h %s"))
	if dirty := git(dir, "status", "--porcelain"); dirty != "" {
		files := strings.Split(dirty, "\n")
		n := len(files)
		if n > 15 {
			files = append(files[:15], "...")
		}
		s += fmt.Sprintf("\nWARNING: %d uncommitted path(s), only on this machine:\n  %s", n, strings.Join(files, "\n  "))
	}
	if git(dir, "rev-parse", "--abbrev-ref", "@{upstream}") == "" {
		s += "\nWARNING: this branch has no upstream, so its commits may exist only on this machine"
	} else if n := git(dir, "rev-list", "--count", "@{upstream}..HEAD"); n != "0" {
		s += fmt.Sprintf("\nWARNING: %s commit(s) not pushed, only on this machine", n)
	}
	return s
}
