package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	gh "github.com/cli/go-gh/v2"
	"github.com/spf13/pflag"
	"gopkg.in/yaml.v3"
)

func init() {
	os.Setenv("GH_PROMPT_DISABLED", "1")
	os.Setenv("NO_COLOR", "1")
	os.Setenv("CLICOLOR", "0")
}

const (
	defaultGitHubHost    = "github.com"
	defaultGitHubBaseURL = "https://github.com/"
)

var (
	ownerRE = regexp.MustCompile(`^[A-Za-z0-9](?:-?[A-Za-z0-9]+)*$`)
	repoRE  = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
)

func isValidGitHubOwner(s string) bool {
	return ownerRE.MatchString(s) && len(s) <= 39
}

func isValidGitHubRepo(s string) bool {
	return repoRE.MatchString(s) && len(s) <= 100 && !strings.EqualFold(s, ".") && !strings.EqualFold(s, "..")
}

func runGh(args ...string) (string, string, error) {
	stdout, stderr, err := gh.Exec(args...)
	return stdout.String(), stderr.String(), err
}

// ghRun runs a gh command and prints its output. It exits on error.
func ghRun(args ...string) {
	if err := runGhWithErr(args...); err != nil {
		os.Exit(1)
	}
}

// runGhWithErr runs a gh command, prints its output, and returns any error.
func runGhWithErr(args ...string) error {
	out, errOut, err := runGh(args...)
	if out != "" {
		fmt.Fprint(os.Stdout, out)
	}
	if errOut != "" {
		fmt.Fprint(os.Stderr, errOut)
	}
	return err
}

type PR struct {
	Number      int    `json:"number"`
	State       string `json:"state"`
	BaseRefName string `json:"baseRefName"`
	IsDraft     bool   `json:"isDraft"`
}

type Branch struct {
	Name        string `json:"name"`
	Head        string `json:"head"`
	Base        string `json:"base"`
	IsCurrent   bool   `json:"isCurrent"`
	IsMerged    bool   `json:"isMerged"`
	IsQueued    bool   `json:"isQueued"`
	NeedsRebase bool   `json:"needsRebase"`
}

type Stack struct {
	Trunk    string   `json:"trunk"`
	Current  string   `json:"currentBranch"`
	Branches []Branch `json:"branches"`
}

type Config struct {
	Submit SubmitConfig `json:"submit" yaml:"submit"`
	Sync   SyncConfig   `json:"sync" yaml:"sync"`
	Merge  MergeConfig  `json:"merge" yaml:"merge"`
}

type SubmitConfig struct {
	Draft     *bool    `json:"draft,omitempty" yaml:"draft,omitempty"`
	Open      *bool    `json:"open,omitempty" yaml:"open,omitempty"`
	Auto      *bool    `json:"auto,omitempty" yaml:"auto,omitempty"`
	Remote    string   `json:"remote,omitempty" yaml:"remote,omitempty"`
	Labels    []string `json:"labels,omitempty" yaml:"labels,omitempty"`
	Reviewers []string `json:"reviewers,omitempty" yaml:"reviewers,omitempty"`
	Assignees []string `json:"assignees,omitempty" yaml:"assignees,omitempty"`
}

type SyncConfig struct {
	Remote string `json:"remote,omitempty" yaml:"remote,omitempty"`
}

type MergeConfig struct {
	Squash    *bool `json:"squash,omitempty" yaml:"squash,omitempty"`
	Rebase    *bool `json:"rebase,omitempty" yaml:"rebase,omitempty"`
	NoDelete  *bool `json:"no-delete-branch,omitempty" yaml:"no-delete-branch,omitempty"`
	Admin     *bool `json:"admin,omitempty" yaml:"admin,omitempty"`
	AutoMerge *bool `json:"auto,omitempty" yaml:"auto,omitempty"`
}

func ghStackView() Stack {
	out, _, err := gh.Exec("extension", "exec", "stack", "view", "--json")
	if err != nil {
		fmt.Fprintln(os.Stderr, "failed to load stack view:", err)
		os.Exit(1)
	}
	var stack Stack
	if err := json.Unmarshal(out.Bytes(), &stack); err != nil {
		fmt.Fprintln(os.Stderr, "failed to parse stack view:", err)
		os.Exit(1)
	}
	return stack
}

func ghPrView(branch, repo, host string) (*PR, error) {
	args := []string{"pr", "view", branch, "--repo", repoWithHost(host, repo), "--json", "number,state,baseRefName,isDraft"}
	out, errOut, err := gh.Exec(args...)
	if err != nil {
		// only a missing PR is the nil case; everything else is a real error
		errText := strings.ToLower(errOut.String())
		if strings.Contains(errText, "no pull requests found") {
			return nil, nil
		}
		return nil, err
	}
	outStr := strings.TrimSpace(out.String())
	if outStr == "" {
		return nil, nil
	}
	var pr PR
	if err := json.Unmarshal(out.Bytes(), &pr); err != nil {
		return nil, err
	}
	return &pr, nil
}

func gitCommitsBetween(base, branch string) ([]string, error) {
	rev := base + ".." + branch
	out, err := exec.Command("git", "log", "--format=%s", "--reverse", "--end-of-options", rev).Output()
	if err != nil {
		return nil, fmt.Errorf("git log %s: %w", rev, err)
	}
	var commits []string
	for _, line := range strings.Split(string(out), "\n") {
		if c := strings.TrimSpace(line); c != "" {
			commits = append(commits, c)
		}
	}
	return commits, nil
}

func prTitleAndBody(branch, base string) (string, []string, error) {
	commits, err := gitCommitsBetween(base, branch)
	if err != nil {
		return "", nil, err
	}
	if len(commits) == 0 {
		return "", nil, nil
	}
	if len(commits) == 1 {
		return commits[0], nil, nil
	}
	return commits[0], commits[1:], nil
}

func repoInfo() (current, parent, currentHost, parentHost string, err error) {
	stdout, _, err := gh.Exec("repo", "view", "--json", "nameWithOwner,url,parent")
	if err != nil {
		return "", "", "", "", fmt.Errorf("gh repo view: %w", err)
	}
	var result struct {
		NameWithOwner string `json:"nameWithOwner"`
		URL           string `json:"url"`
		Parent        *struct {
			NameWithOwner string `json:"nameWithOwner"`
			URL           string `json:"url"`
		} `json:"parent"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
		return "", "", "", "", fmt.Errorf("parse repo view: %w", err)
	}
	current = result.NameWithOwner
	currentHost, _, _, err = parseGitRemote(result.URL)
	if err != nil {
		return "", "", "", "", fmt.Errorf("parse current repo url %q: %w", result.URL, err)
	}
	if result.Parent != nil {
		parent = result.Parent.NameWithOwner
		parentHost, _, _, err = parseGitRemote(result.Parent.URL)
		if err != nil {
			return "", "", "", "", fmt.Errorf("parse parent repo url %q: %w", result.Parent.URL, err)
		}
	}
	return
}

func remoteInfo(remote string) (host, owner, repo string, err error) {
	if remote == "" {
		// prefer origin; otherwise pick the first git remote
		if out, err := exec.Command("git", "remote").Output(); err == nil {
			remotes := strings.Fields(string(out))
			for _, r := range remotes {
				if r == "origin" {
					remote = r
					break
				}
			}
			if remote == "" && len(remotes) > 0 {
				remote = remotes[0]
			}
		}
	}
	if remote == "" {
		return "", "", "", fmt.Errorf("no git remote configured")
	}
	url, err := exec.Command("git", "remote", "get-url", "--push", remote).Output()
	if err != nil {
		return "", "", "", fmt.Errorf("git remote get-url --push %s: %w", remote, err)
	}
	host, owner, repo, err = parseGitRemote(strings.TrimSpace(string(url)))
	return
}

// splitScpHostPath finds the host/path separator in an scp-style remote.
// It handles bracketed IPv6 hosts and ordinary host:path forms.
func splitScpHostPath(s string) (host, path string, ok bool) {
	if strings.HasPrefix(s, "[") {
		if close := strings.Index(s, "]"); close != -1 && close+1 < len(s) && s[close+1] == ':' {
			return s[:close+1], s[close+2:], true
		}
		return s, "", false
	}
	if colon := strings.Index(s, ":"); colon != -1 {
		return s[:colon], s[colon+1:], true
	}
	return s, "", false
}

// parseGitRemote parses a git remote URL into host (port-stripped for comparison), owner, and repo.
// It validates owner/repo are safe GitHub slugs and returns an error for local paths.
func parseGitRemote(raw string) (host, owner, repo string, err error) {
	raw = strings.TrimSpace(raw)
	if strings.HasSuffix(raw, ".git") {
		raw = raw[:len(raw)-4]
	}
	// scp-style remotes have no scheme and use ':' to separate host/path.
	// Normalize them to ssh:// so url.Parse can handle them.
	if !strings.Contains(raw, "://") {
		if at := strings.Index(raw, "@"); at != -1 {
			parts := strings.SplitN(raw, "@", 2)
			if hostPart, pathPart, ok := splitScpHostPath(parts[1]); ok {
				raw = "ssh://" + parts[0] + "@" + hostPart + "/" + pathPart
			} else {
				raw = "ssh://" + parts[0] + "@" + parts[1]
			}
		} else if hostPart, pathPart, ok := splitScpHostPath(raw); ok {
			// optional-user scp form: host:owner/repo
			// avoid treating a Windows drive letter (C:/...) as a remote
			if len(hostPart) > 1 {
				raw = "ssh://" + hostPart + "/" + pathPart
			}
		}
	}
	u, parseErr := url.Parse(raw)
	if parseErr != nil || u.Host == "" {
		return "", "", "", fmt.Errorf("could not parse remote URL")
	}
	host = u.Hostname()
	path := strings.Trim(u.Path, "/")
	parts := strings.Split(path, "/")
	var clean []string
	for _, p := range parts {
		if p != "" {
			clean = append(clean, p)
		}
	}
	if len(clean) < 2 {
		return "", "", "", fmt.Errorf("could not parse remote URL for host %q: expected owner/repo", u.Host)
	}
	owner = clean[len(clean)-2]
	repo = clean[len(clean)-1]
	if !isValidGitHubOwner(owner) || !isValidGitHubRepo(repo) {
		return "", "", "", fmt.Errorf("invalid owner/repo in remote URL for host %q", u.Host)
	}
	return host, owner, repo, nil
}

var knownHostCache = map[string]bool{}

func isKnownHost(host string) bool {
	if host == "" || strings.EqualFold(host, defaultGitHubHost) {
		return true
	}
	if v, ok := knownHostCache[host]; ok {
		return v
	}
	out, _, err := gh.Exec("auth", "status", "--hostname", host, "--json", "hosts")
	ok := false
	if err == nil {
		var status struct {
			Hosts map[string][]json.RawMessage `json:"hosts"`
		}
		if json.Unmarshal(out.Bytes(), &status) == nil {
			for _, entry := range status.Hosts[host] {
				var auth struct {
					State string `json:"state"`
				}
				if json.Unmarshal(entry, &auth) == nil && auth.State == "success" {
					ok = true
					break
				}
			}
		}
	}
	knownHostCache[host] = ok
	return ok
}

func isOrgOwner(owner, host string) (bool, error) {
	if !isValidGitHubOwner(owner) {
		return false, fmt.Errorf("invalid GitHub owner: %s", owner)
	}
	if !isKnownHost(host) {
		return false, fmt.Errorf("host %q is not a known authenticated GitHub host", host)
	}
	// /users/{owner} works for both user and organization accounts and returns a type field.
	args := []string{"api"}
	if host != "" && !strings.EqualFold(host, defaultGitHubHost) {
		args = append(args, "--hostname", host)
	}
	args = append(args, "users/"+url.PathEscape(owner), "--jq", ".type")
	out, errOut, err := gh.Exec(args...)
	if err == nil {
		return strings.TrimSpace(out.String()) == "Organization", nil
	}
	if strings.Contains(strings.ToLower(errOut.String()), "not found") ||
		strings.Contains(strings.ToLower(errOut.String()), "404") {
		return false, nil
	}
	return false, fmt.Errorf("gh api users/%s: %w", owner, err)
}

// repoWithHost returns a --repo value that may include an explicit host.
func repoWithHost(host, repo string) string {
	if host == "" {
		return repo
	}
	return host + "/" + repo
}

func ensurePRBase(pr *PR, base, repo, host string) error {
	if pr == nil || pr.State != "OPEN" {
		return nil
	}
	if pr.BaseRefName == base {
		return nil
	}
	return runGhWithErr("pr", "edit", strconv.Itoa(pr.Number), "--repo", repoWithHost(host, repo), "--base", base)
}

func baseForBranch(stack Stack, i int) string {
	if i > 0 {
		return stack.Branches[i-1].Name
	}
	return stack.Trunk
}

// branchPRInfo captures the PR and repository context for a stack branch.
type branchPRInfo struct {
	pr   *PR
	repo string
	host string
}

// prURL returns a web URL for a pull request.
func prURL(host, repo string, number int) string {
	if host == "" || strings.EqualFold(host, defaultGitHubHost) {
		return fmt.Sprintf("%s%s/pull/%d", defaultGitHubBaseURL, repo, number)
	}
	return fmt.Sprintf("https://%s/%s/pull/%d", host, repo, number)
}

// escapeTableCell escapes characters that would break a GFM table cell.
func escapeTableCell(s string) string {
	s = strings.ReplaceAll(s, "|", "\\|")
	s = strings.ReplaceAll(s, "\n", " ")
	return s
}

// formatStackTable renders a GFM table describing the whole stack from top to trunk.
func formatStackTable(stack Stack, current string, prs map[string]branchPRInfo, titles map[string]string) string {
	var b strings.Builder
	fmt.Fprintln(&b, "## Stack")
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "| # | Title | Pull request | Branch |")
	fmt.Fprintln(&b, "|---|-------|--------------|--------|")

	n := len(stack.Branches)
	for i, row := 0, n-1; i < n; i, row = i+1, row-1 {
		br := stack.Branches[row]
		title := titles[br.Name]
		if title == "" {
			title = br.Name
		}
		title = escapeTableCell(title)

		prCell := ""
		if info, ok := prs[br.Name]; ok && info.pr != nil {
			prCell = fmt.Sprintf("[#%d](%s)", info.pr.Number, prURL(info.host, info.repo, info.pr.Number))
		}

		branchCell := fmt.Sprintf("`%s`", escapeTableCell(br.Name))

		if br.Name == current {
			title = "**" + title + "**"
			if prCell != "" {
				prCell = "**" + prCell + "**"
			}
			branchCell = "**" + branchCell + "**"
		}

		fmt.Fprintf(&b, "| %d | %s | %s | %s |\n", i+1, title, prCell, branchCell)
	}

	trunkTitle := escapeTableCell(stack.Trunk)
	fmt.Fprintf(&b, "| | _%s_ | | `%s` |\n", trunkTitle, escapeTableCell(stack.Trunk))
	return strings.TrimRight(b.String(), "\n")
}

// buildPRBody combines a stack table with the remaining commit subjects for a branch.
func buildPRBody(stack Stack, current string, prs map[string]branchPRInfo, titles map[string]string, commits []string) string {
	body := formatStackTable(stack, current, prs, titles)
	if len(commits) > 0 {
		body += "\n\n### Commits\n\n" + strings.Join(commits, "\n")
	}
	return body
}

// findPRForBranch locates an existing PR for a branch.
// All branches are scoped to the current (fork) repo by default. Branch 0 in
// a fork additionally falls back to the parent repo so existing PRs that were
// submitted upstream can still be found and updated; when no existing PR is
// found, the bottom PR is created in the upstream parent repo.
func findPRForBranch(branch, current, parent, currentHost, parentHost string, i int) (*PR, string, string, error) {
	pr, err := ghPrView(branch, current, currentHost)
	if err != nil {
		return nil, "", "", err
	}
	if pr != nil {
		return pr, current, currentHost, nil
	}
	if i == 0 && parent != "" {
		pr, err = ghPrView(branch, parent, parentHost)
		if err != nil {
			return nil, "", "", err
		}
		if pr != nil {
			return pr, parent, parentHost, nil
		}
		return nil, parent, parentHost, nil
	}
	return nil, current, currentHost, nil
}

func pushStack(remote string) {
	args := []string{"extension", "exec", "stack", "push"}
	if remote != "" {
		args = append(args, "--remote", remote)
	}
	ghRun(args...)
}

func cmdSubmit(args []string) {
	fs := pflag.NewFlagSet("submit", pflag.ExitOnError)
	auto := fs.Bool("auto", true, "Use auto-generated titles (default).")
	open := fs.Bool("open", false, "Mark PRs as ready for review.")
	draft := fs.Bool("draft", false, "Create PRs as drafts (default without --open).")
	remote := fs.String("remote", "", "Remote to push to.")
	fs.Parse(args)

	cfg, _, err := loadConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to load config: %v\n", err)
		os.Exit(1)
	}
	applySubmitConfig(cfg, fs, open, draft, auto, remote)
	extraArgs := submitCreateExtraArgs(cfg)

	if *open && *draft {
		fmt.Fprintln(os.Stderr, "error: submit.open and submit.draft are mutually exclusive; set only one of them")
		os.Exit(1)
	}
	if *draft {
		*open = false
	}

	pushStack(*remote)
	stack := ghStackView()
	if len(stack.Branches) == 0 {
		fmt.Println("No branches in stack.")
		return
	}

	current, parent, currentHost, parentHost, err := repoInfo()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to determine repo info: %v\n", err)
		os.Exit(1)
	}
	headHost, headOwner, headRepoName, err := remoteInfo(*remote)
	if err != nil {
		// no remote configured or unparsable; let gh pr create infer from repo
		fmt.Fprintf(os.Stderr, "warning: could not resolve remote info: %v\n", err)
		headHost = ""
		headOwner = ""
		headRepoName = ""
	}
	headRepo := ""
	if headOwner != "" && headRepoName != "" {
		headRepo = headOwner + "/" + headRepoName
	}

	headOwnerIsOrg := false
	var headOwnerOrgErr error
	if headOwner != "" {
		headOwnerIsOrg, headOwnerOrgErr = isOrgOwner(headOwner, headHost)
	}

	branchTitles := make(map[string]string)
	branchCommits := make(map[string][]string)
	infos := make(map[string]branchPRInfo)

	errors := 0
	for i, br := range stack.Branches {
		base := baseForBranch(stack, i)

		title, commits, err := prTitleAndBody(br.Name, base)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to read commits for %s: %v\n", br.Name, err)
		} else if title != "" {
			branchTitles[br.Name] = title
			branchCommits[br.Name] = commits
		}

		pr, prRepo, prHost, err := findPRForBranch(br.Name, current, parent, currentHost, parentHost, i)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to look up PR for %s: %v\n", br.Name, err)
			errors++
			continue
		}

		switch {
		case pr != nil && pr.State == "OPEN":
			if err := ensurePRBase(pr, base, prRepo, prHost); err != nil {
				fmt.Fprintf(os.Stderr, "Failed to update PR for %s: %v\n", br.Name, err)
				errors++
				continue
			}
			if *open && pr.IsDraft {
				if err := runGhWithErr("pr", "ready", strconv.Itoa(pr.Number), "--repo", repoWithHost(prHost, prRepo)); err != nil {
					fmt.Fprintf(os.Stderr, "Failed to mark PR for %s as ready: %v\n", br.Name, err)
					errors++
					continue
				}
			}
			fmt.Printf("Updated PR #%d for %s -> %s\n", pr.Number, br.Name, base)
			infos[br.Name] = branchPRInfo{pr: pr, repo: prRepo, host: prHost}
		case pr != nil:
			fmt.Printf("PR for %s is %s, skipping\n", br.Name, pr.State)
			infos[br.Name] = branchPRInfo{pr: pr, repo: prRepo, host: prHost}
		default:
			prOwner := prRepo
			if j := strings.Index(prRepo, "/"); j != -1 {
				prOwner = prRepo[:j]
			}

			// Repos are identical only when both the slug and the host match.
			crossRepo := headRepo != "" && (!strings.EqualFold(headRepo, prRepo) || !strings.EqualFold(headHost, prHost))
			useAPI := false
			errorOut := ""
			if crossRepo {
				switch {
				case headHost == "" || prHost == "":
					errorOut = fmt.Sprintf("head or base host unknown for cross-repo PR creation (head: %s, base: %s)", headHost, prHost)
				case !strings.EqualFold(headHost, prHost):
					errorOut = fmt.Sprintf("cross-host PR creation is not supported (head host: %s, base host: %s)", headHost, prHost)
				case strings.EqualFold(headOwner, prOwner):
					// same-owner fork: disambiguate the head repo via the API
					useAPI = true
				default:
					// If we can't determine whether the head owner is an organization,
					// keep the API head_repo path rather than falling back to gh pr create,
					// which does not support organization-owned forks.
					if headOwnerOrgErr != nil {
						useAPI = true
					} else {
						useAPI = headOwnerIsOrg
					}
				}
			}
			if errorOut != "" {
				fmt.Fprintf(os.Stderr, "Failed to create PR for %s: %s\n", br.Name, errorOut)
				errors++
				continue
			}

			title := ""
			commits := []string(nil)
			if *auto || useAPI {
				var ok bool
				title, ok = branchTitles[br.Name]
				commits = branchCommits[br.Name]
				if !ok || title == "" {
					fmt.Printf("Skipping %s: no commits to create a PR\n", br.Name)
					continue
				}
			}

			body := ""
			if *auto || useAPI {
				body = buildPRBody(stack, br.Name, infos, branchTitles, commits)
			}

			if useAPI {
				apiArgs := []string{
					"api", "--hostname", prHost,
					"--method", "POST", "repos/" + prRepo + "/pulls",
					"-f", "title=" + title,
					"-f", "body=" + body,
					"-f", "base=" + base,
					"-f", "head=" + br.Name,
					"-f", "head_repo=" + headRepo,
				}
				if !*open {
					apiArgs = append(apiArgs, "-F", "draft=true")
				}
				apiArgs = append(apiArgs, "--jq", ".html_url")
				if err := runGhWithErr(apiArgs...); err != nil {
					fmt.Fprintf(os.Stderr, "Failed to create PR for %s: %v\n", br.Name, err)
					errors++
					continue
				}
			} else {
				head := br.Name
				if headOwner != "" && !strings.EqualFold(headOwner, prOwner) {
					head = headOwner + ":" + br.Name
				}
				createArgs := []string{"pr", "create", "--repo", repoWithHost(prHost, prRepo), "--base", base, "--head", head}
				if *auto || useAPI {
					createArgs = append(createArgs, "--title", title, "--body", body)
				} else {
					createArgs = append(createArgs, "--fill")
				}
				if !*open {
					createArgs = append(createArgs, "--draft")
				}
				createArgs = append(createArgs, extraArgs...)
				if err := runGhWithErr(createArgs...); err != nil {
					fmt.Fprintf(os.Stderr, "Failed to create PR for %s: %v\n", br.Name, err)
					errors++
					continue
				}
			}

			pr, prRepo, prHost, err = findPRForBranch(br.Name, current, parent, currentHost, parentHost, i)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Failed to look up created PR for %s: %v\n", br.Name, err)
				errors++
				continue
			}
			if pr == nil {
				fmt.Fprintf(os.Stderr, "Created PR for %s but could not find it to update the body\n", br.Name)
				errors++
				continue
			}
			fmt.Printf("Created PR #%d for %s -> %s\n", pr.Number, br.Name, base)
			infos[br.Name] = branchPRInfo{pr: pr, repo: prRepo, host: prHost}
			if useAPI {
				editArgs := prEditMetadataArgs(cfg)
				if len(editArgs) > 0 {
					editArgs = append([]string{"pr", "edit", strconv.Itoa(pr.Number), "--repo", repoWithHost(prHost, prRepo)}, editArgs...)
					if err := runGhWithErr(editArgs...); err != nil {
						fmt.Fprintf(os.Stderr, "Failed to apply labels/reviewers/assignees to PR #%d: %v\n", pr.Number, err)
						errors++
					}
				}
			}
		}
	}

	if *auto {
		for i, br := range stack.Branches {
			info, ok := infos[br.Name]
			if !ok || info.pr == nil || info.pr.State != "OPEN" {
				continue
			}
			if _, ok := branchTitles[br.Name]; !ok {
				continue
			}
			commits := branchCommits[br.Name]
			base := baseForBranch(stack, i)
			body := buildPRBody(stack, br.Name, infos, branchTitles, commits)
			if err := runGhWithErr("pr", "edit", strconv.Itoa(info.pr.Number), "--repo", repoWithHost(info.host, info.repo), "--body", body); err != nil {
				fmt.Fprintf(os.Stderr, "Failed to update PR body for %s: %v\n", br.Name, err)
				errors++
				continue
			}
			fmt.Printf("Updated PR #%d body for %s -> %s\n", info.pr.Number, br.Name, base)
		}
	}

	if errors > 0 {
		fmt.Fprintf(os.Stderr, "submit finished with %d error(s)\n", errors)
		os.Exit(1)
	}
}

func cmdSync(args []string) {
	fs := pflag.NewFlagSet("sync", pflag.ExitOnError)
	remote := fs.String("remote", "", "Remote to sync with.")
	fs.Parse(args)

	cfg, _, err := loadConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to load config: %v\n", err)
		os.Exit(1)
	}
	applySyncConfig(cfg, fs, remote)

	syncArgs := []string{"extension", "exec", "stack", "sync"}
	if *remote != "" {
		syncArgs = append(syncArgs, "--remote", *remote)
	}
	ghRun(syncArgs...)

	stack := ghStackView()
	if len(stack.Branches) == 0 {
		fmt.Println("No branches in stack.")
		return
	}

	current, parent, currentHost, parentHost, err := repoInfo()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to determine repo info: %v\n", err)
		os.Exit(1)
	}

	errors := 0
	for i, br := range stack.Branches {
		base := baseForBranch(stack, i)
		pr, prRepo, prHost, err := findPRForBranch(br.Name, current, parent, currentHost, parentHost, i)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to look up PR for %s: %v\n", br.Name, err)
			errors++
			continue
		}
		if err := ensurePRBase(pr, base, prRepo, prHost); err != nil {
			fmt.Fprintf(os.Stderr, "Failed to update PR for %s: %v\n", br.Name, err)
			errors++
			continue
		}
	}

	if errors > 0 {
		fmt.Fprintf(os.Stderr, "sync finished with %d error(s)\n", errors)
		os.Exit(1)
	}
}

func cmdMerge(args []string) {
	fs := pflag.NewFlagSet("merge", pflag.ExitOnError)
	squash := fs.Bool("squash", false, "Use squash merge.")
	rebase := fs.Bool("rebase", false, "Use rebase merge.")
	noDelete := fs.Bool("no-delete-branch", false, "Do not delete branches after merge.")
	admin := fs.Bool("admin", false, "Use admin privileges to merge.")
	auto := fs.Bool("auto", false, "Enable auto-merge instead of merging immediately.")
	fs.Parse(args)

	cfg, _, err := loadConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to load config: %v\n", err)
		os.Exit(1)
	}
	applyMergeConfig(cfg, fs, squash, rebase, noDelete, admin, auto)

	if *squash && *rebase {
		fmt.Fprintln(os.Stderr, "error: --squash and --rebase are mutually exclusive")
		os.Exit(1)
	}

	stack := ghStackView()
	if len(stack.Branches) == 0 {
		fmt.Println("No stack to merge.")
		return
	}

	current, parent, currentHost, parentHost, err := repoInfo()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to determine repo info: %v\n", err)
		os.Exit(1)
	}

	var method []string
	if *squash {
		method = []string{"--squash"}
	} else if *rebase {
		method = []string{"--rebase"}
	} else {
		method = []string{"--merge"}
	}

	var deleteFlag, adminFlag, autoFlag []string
	if !*noDelete {
		deleteFlag = []string{"--delete-branch"}
	}
	if *admin {
		adminFlag = []string{"--admin"}
	}
	if *auto {
		autoFlag = []string{"--auto"}
	}

	errors := 0
	for i := len(stack.Branches) - 1; i >= 0; i-- {
		br := stack.Branches[i]
		pr, prRepo, prHost, err := findPRForBranch(br.Name, current, parent, currentHost, parentHost, i)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to look up PR for %s: %v\n", br.Name, err)
			errors++
			continue
		}
		if pr == nil {
			fmt.Printf("No open PR for %s, skipping\n", br.Name)
			continue
		}
		if pr.State != "OPEN" {
			fmt.Printf("PR for %s is %s, skipping\n", br.Name, pr.State)
			continue
		}
		mergeArgs := []string{"pr", "merge", strconv.Itoa(pr.Number), "--repo", repoWithHost(prHost, prRepo)}
		mergeArgs = append(mergeArgs, method...)
		mergeArgs = append(mergeArgs, deleteFlag...)
		mergeArgs = append(mergeArgs, adminFlag...)
		mergeArgs = append(mergeArgs, autoFlag...)
		if err := runGhWithErr(mergeArgs...); err != nil {
			fmt.Fprintf(os.Stderr, "Failed to merge PR for %s: %v\n", br.Name, err)
			errors++
			continue
		}
		fmt.Printf("Merged PR #%d for %s\n", pr.Number, br.Name)
	}

	if errors > 0 {
		fmt.Fprintf(os.Stderr, "merge finished with %d error(s)\n", errors)
		os.Exit(1)
	}
}

func passthrough(args []string) {
	ghRun(append([]string{"extension", "exec", "stack"}, args...)...)
}

// manifestVersion parses a gh extension manifest and returns the repo slug
// (owner/name) and version tag. It falls back to the default repo slug when the
// manifest does not contain owner and name.
func manifestVersion(manifest []byte) (repo, version string) {
	repo = "ThePlenkov/gh-stackx"
	var owner, name, tag string
	for _, line := range strings.Split(string(manifest), "\n") {
		key, val, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok {
			continue
		}
		switch strings.TrimSpace(key) {
		case "owner":
			owner = strings.TrimSpace(val)
		case "name":
			name = strings.TrimSpace(val)
		case "tag":
			tag = strings.TrimSpace(val)
		}
	}
	if owner != "" && name != "" {
		repo = owner + "/" + name
	}
	return repo, tag
}

// printVersion prints the extension repo and version read from manifest.yml
// located next to the executable, falling back to the bare repo name.
func printVersion() {
	repo, version := "ThePlenkov/gh-stackx", ""
	if exe, err := os.Executable(); err == nil {
		manifestPath := filepath.Join(filepath.Dir(exe), "manifest.yml")
		if data, err := os.ReadFile(manifestPath); err == nil {
			repo, version = manifestVersion(data)
		}
	}
	if version != "" {
		fmt.Printf("%s %s\n", repo, version)
	} else {
		fmt.Println(repo)
	}
}

const defaultConfigYAML = `# gh-stackx default configuration
# Uncomment and edit the values you want to use as defaults.

submit:
  # open: true
  # draft: false
  # auto: true
  # remote: origin
  # labels:
  #   - enhancement
  # reviewers:
  #   - user1
  # assignees:
  #   - user1

sync:
  # remote: origin

merge:
  # squash: false
  # rebase: false
  # no-delete-branch: false
  # admin: false
  # auto: false
`

func configSearchPaths() []string {
	paths := []string{
		".gh-stackx.yaml",
		".gh-stackx.yml",
		".gh-stackx.json",
	}
	if home, err := os.UserHomeDir(); err == nil {
		paths = append(paths,
			filepath.Join(home, ".config", "gh-stackx", "config.yaml"),
			filepath.Join(home, ".config", "gh-stackx", "config.yml"),
			filepath.Join(home, ".config", "gh-stackx", "config.json"),
			filepath.Join(home, ".gh-stackx.yaml"),
			filepath.Join(home, ".gh-stackx.yml"),
			filepath.Join(home, ".gh-stackx.json"),
		)
	}
	return paths
}

func loadConfig() (*Config, string, error) {
	for _, p := range configSearchPaths() {
		data, err := os.ReadFile(p)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, "", err
		}
		var cfg Config
		ext := strings.ToLower(filepath.Ext(p))
		switch ext {
		case ".yaml", ".yml":
			if err := yaml.Unmarshal(data, &cfg); err != nil {
				return nil, p, err
			}
		case ".json":
			if err := json.Unmarshal(data, &cfg); err != nil {
				return nil, p, err
			}
		default:
			if err := yaml.Unmarshal(data, &cfg); err != nil {
				return nil, p, err
			}
		}
		return &cfg, p, nil
	}
	return &Config{}, "", nil
}

func marshalConfig(cfg *Config, path string) ([]byte, error) {
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".yaml", ".yml":
		return yaml.Marshal(cfg)
	case ".json":
		data, err := json.MarshalIndent(cfg, "", "  ")
		if err != nil {
			return nil, err
		}
		return append(data, '\n'), nil
	default:
		return yaml.Marshal(cfg)
	}
}

func writeConfig(path string, cfg *Config) error {
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to write through symlinked config file %s", path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	data, err := marshalConfig(cfg, path)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0644)
}

func parseBoolPtr(s string) (*bool, error) {
	switch strings.ToLower(s) {
	case "true", "1", "yes", "on":
		t := true
		return &t, nil
	case "false", "0", "no", "off":
		f := false
		return &f, nil
	case "unset", "null", "none", "":
		return nil, nil
	default:
		return nil, fmt.Errorf("invalid boolean value %q", s)
	}
}

func splitConfigList(value string) []string {
	if value == "" {
		return nil
	}
	parts := strings.Split(value, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func setConfigValue(cfg *Config, key, value string) error {
	parts := strings.SplitN(key, ".", 2)
	if len(parts) != 2 {
		return fmt.Errorf("config key must be in the form <section>.<field>, got %q", key)
	}
	section, field := parts[0], parts[1]
	switch section {
	case "submit":
		switch field {
		case "open", "draft", "auto":
			v, err := parseBoolPtr(value)
			if err != nil {
				return err
			}
			switch field {
			case "open":
				cfg.Submit.Open = v
			case "draft":
				cfg.Submit.Draft = v
			case "auto":
				cfg.Submit.Auto = v
			}
		case "remote":
			cfg.Submit.Remote = value
		case "labels":
			cfg.Submit.Labels = splitConfigList(value)
		case "reviewers":
			cfg.Submit.Reviewers = splitConfigList(value)
		case "assignees":
			cfg.Submit.Assignees = splitConfigList(value)
		default:
			return fmt.Errorf("unknown submit config key %q", field)
		}
	case "sync":
		if field != "remote" {
			return fmt.Errorf("unknown sync config key %q", field)
		}
		cfg.Sync.Remote = value
	case "merge":
		switch field {
		case "squash":
			v, err := parseBoolPtr(value)
			if err != nil {
				return err
			}
			cfg.Merge.Squash = v
		case "rebase":
			v, err := parseBoolPtr(value)
			if err != nil {
				return err
			}
			cfg.Merge.Rebase = v
		case "no-delete-branch":
			v, err := parseBoolPtr(value)
			if err != nil {
				return err
			}
			cfg.Merge.NoDelete = v
		case "admin":
			v, err := parseBoolPtr(value)
			if err != nil {
				return err
			}
			cfg.Merge.Admin = v
		case "auto":
			v, err := parseBoolPtr(value)
			if err != nil {
				return err
			}
			cfg.Merge.AutoMerge = v
		default:
			return fmt.Errorf("unknown merge config key %q", field)
		}
	default:
		return fmt.Errorf("unknown config section %q", section)
	}
	return nil
}

func getConfigValue(cfg *Config, key string) (string, bool) {
	parts := strings.SplitN(key, ".", 2)
	if len(parts) != 2 {
		return "", false
	}
	section, field := parts[0], parts[1]
	boolStr := func(v *bool) string {
		if v == nil {
			return "(not set)"
		}
		return strconv.FormatBool(*v)
	}
	switch section {
	case "submit":
		switch field {
		case "open":
			return boolStr(cfg.Submit.Open), true
		case "draft":
			return boolStr(cfg.Submit.Draft), true
		case "auto":
			return boolStr(cfg.Submit.Auto), true
		case "remote":
			return cfg.Submit.Remote, true
		case "labels":
			return strings.Join(cfg.Submit.Labels, ","), true
		case "reviewers":
			return strings.Join(cfg.Submit.Reviewers, ","), true
		case "assignees":
			return strings.Join(cfg.Submit.Assignees, ","), true
		}
	case "sync":
		if field == "remote" {
			return cfg.Sync.Remote, true
		}
	case "merge":
		switch field {
		case "squash":
			return boolStr(cfg.Merge.Squash), true
		case "rebase":
			return boolStr(cfg.Merge.Rebase), true
		case "no-delete-branch":
			return boolStr(cfg.Merge.NoDelete), true
		case "admin":
			return boolStr(cfg.Merge.Admin), true
		case "auto":
			return boolStr(cfg.Merge.AutoMerge), true
		}
	}
	return "", false
}

func cmdConfig(args []string) {
	if len(args) == 0 {
		cfg, path, err := loadConfig()
		if err != nil {
			fmt.Fprintf(os.Stderr, "failed to load config: %v\n", err)
			os.Exit(1)
		}
		cmdConfigShow(cfg, path)
		return
	}
	switch args[0] {
	case "init":
		cmdConfigInit(args[1:])
	case "get":
		cfg, _, err := loadConfig()
		if err != nil {
			fmt.Fprintf(os.Stderr, "failed to load config: %v\n", err)
			os.Exit(1)
		}
		cmdConfigGet(args[1:], cfg)
	case "set":
		cmdConfigSet(args[1:])
	default:
		fmt.Fprintf(os.Stderr, "unknown config subcommand %q\n", args[0])
		fmt.Fprintln(os.Stderr, "usage: gh stackx config [init|get|set]")
		os.Exit(1)
	}
}

func configInitTarget(force bool) (string, error) {
	for _, candidate := range []string{".gh-stackx.yaml", ".gh-stackx.yml", ".gh-stackx.json"} {
		if _, err := os.Stat(candidate); err == nil {
			if !force {
				return "", fmt.Errorf("%s already exists; use --force to overwrite", candidate)
			}
			return candidate, nil
		}
	}
	return ".gh-stackx.yaml", nil
}

func writeConfigInitTemplate(path string) error {
	if strings.EqualFold(filepath.Ext(path), ".json") {
		data, err := marshalConfig(&Config{}, path)
		if err != nil {
			return err
		}
		return os.WriteFile(path, data, 0644)
	}
	return os.WriteFile(path, []byte(defaultConfigYAML), 0644)
}

func cmdConfigInit(args []string) {
	fs := pflag.NewFlagSet("config init", pflag.ExitOnError)
	force := fs.Bool("force", false, "Overwrite an existing config file.")
	if err := fs.Parse(args); err != nil {
		fmt.Fprintf(os.Stderr, "failed to parse flags: %v\n", err)
		os.Exit(1)
	}
	target, err := configInitTarget(*force)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	if err := writeConfigInitTemplate(target); err != nil {
		fmt.Fprintf(os.Stderr, "failed to write %s: %v\n", target, err)
		os.Exit(1)
	}
	fmt.Println("Created", target)
}

func cmdConfigShow(cfg *Config, path string) {
	if path == "" {
		fmt.Println("# No gh-stackx config file found; using CLI defaults only.")
	} else {
		fmt.Printf("# Configured values from %s (unset keys fall back to CLI defaults)\n", path)
	}
	data, err := yaml.Marshal(cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to marshal config: %v\n", err)
		os.Exit(1)
	}
	fmt.Print(string(data))
}

func cmdConfigGet(args []string, cfg *Config) {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: gh stackx config get <key>")
		os.Exit(1)
	}
	key := args[0]
	if value, ok := getConfigValue(cfg, key); ok {
		fmt.Println(value)
		return
	}
	fmt.Fprintf(os.Stderr, "unknown config key %q\n", key)
	os.Exit(1)
}

func cmdConfigSet(args []string) {
	if len(args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: gh stackx config set <key> <value>")
		os.Exit(1)
	}
	key, value := args[0], args[1]
	cfg, path, err := loadConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to load config: %v\n", err)
		os.Exit(1)
	}
	if path == "" {
		path = ".gh-stackx.yaml"
	}
	if err := setConfigValue(cfg, key, value); err != nil {
		fmt.Fprintf(os.Stderr, "failed to set config key %q: %v\n", key, err)
		os.Exit(1)
	}
	if err := writeConfig(path, cfg); err != nil {
		fmt.Fprintf(os.Stderr, "failed to write %s: %v\n", path, err)
		os.Exit(1)
	}
	fmt.Printf("Set %s = %s in %s\n", key, value, path)
}

func prEditMetadataArgs(cfg *Config) []string {
	if cfg == nil {
		return nil
	}
	var args []string
	for _, l := range cfg.Submit.Labels {
		args = append(args, "--add-label", l)
	}
	for _, r := range cfg.Submit.Reviewers {
		args = append(args, "--add-reviewer", r)
	}
	for _, a := range cfg.Submit.Assignees {
		args = append(args, "--add-assignee", a)
	}
	return args
}

func submitCreateExtraArgs(cfg *Config) []string {
	if cfg == nil {
		return nil
	}
	var args []string
	for _, l := range cfg.Submit.Labels {
		args = append(args, "--label", l)
	}
	for _, r := range cfg.Submit.Reviewers {
		args = append(args, "--reviewer", r)
	}
	for _, a := range cfg.Submit.Assignees {
		args = append(args, "--assignee", a)
	}
	return args
}

func applySubmitConfig(cfg *Config, fs *pflag.FlagSet, open, draft, auto *bool, remote *string) {
	if cfg == nil {
		return
	}
	if !fs.Changed("open") && !fs.Changed("draft") && cfg.Submit.Open != nil {
		*open = *cfg.Submit.Open
	}
	if !fs.Changed("draft") && !fs.Changed("open") && cfg.Submit.Draft != nil {
		*draft = *cfg.Submit.Draft
	}
	if !fs.Changed("auto") && cfg.Submit.Auto != nil {
		*auto = *cfg.Submit.Auto
	}
	if !fs.Changed("remote") && cfg.Submit.Remote != "" {
		*remote = cfg.Submit.Remote
	}
}

func applySyncConfig(cfg *Config, fs *pflag.FlagSet, remote *string) {
	if cfg == nil || fs.Changed("remote") || cfg.Sync.Remote == "" {
		return
	}
	*remote = cfg.Sync.Remote
}

func applyMergeConfig(cfg *Config, fs *pflag.FlagSet, squash, rebase, noDelete, admin, auto *bool) {
	if cfg == nil {
		return
	}
	if !fs.Changed("squash") && !fs.Changed("rebase") && cfg.Merge.Squash != nil {
		*squash = *cfg.Merge.Squash
	}
	if !fs.Changed("rebase") && !fs.Changed("squash") && cfg.Merge.Rebase != nil {
		*rebase = *cfg.Merge.Rebase
	}
	if !fs.Changed("no-delete-branch") && cfg.Merge.NoDelete != nil {
		*noDelete = *cfg.Merge.NoDelete
	}
	if !fs.Changed("admin") && cfg.Merge.Admin != nil {
		*admin = *cfg.Merge.Admin
	}
	if !fs.Changed("auto") && cfg.Merge.AutoMerge != nil {
		*auto = *cfg.Merge.AutoMerge
	}
}

func main() {
	if len(os.Args) < 2 {
		ghRun("extension", "exec", "stack")
		return
	}

	switch os.Args[1] {
	case "submit":
		cmdSubmit(os.Args[2:])
	case "sync":
		cmdSync(os.Args[2:])
	case "merge":
		cmdMerge(os.Args[2:])
	case "config":
		cmdConfig(os.Args[2:])
	case "view":
		passthrough(os.Args[1:])
	case "version", "--version", "-v":
		printVersion()
	default:
		passthrough(os.Args[1:])
	}
}
