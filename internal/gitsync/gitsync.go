// Package gitsync compares repository files and publishes synchronization pull requests.
package gitsync

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nieomylnieja/gitsync/internal/config"
	"github.com/nieomylnieja/gitsync/internal/diff"
)

// Command selects interactive synchronization or comparison without applying patches.
type Command int

// Supported synchronization commands.
const (
	CommandSync Command = iota
	CommandDiff
)

const (
	gitsyncUpdateBranch = "gitsync-update"
	commitBaseMessage   = "chore: gitsync update"
	promptMessage       = "Accept hunk? [Y|y|n|i|h]: "
	gitsyncURL          = "https://github.com/nieomylnieja/gitsync"
)

// Run updates local clones and compares files, then commits and publishes accepted changes for CommandSync.
func Run(conf *config.Config, command Command) error {
	if err := checkDependencies(); err != nil {
		return err
	}
	// #nosec G304
	if err := os.MkdirAll(conf.GetStorePath(), 0o750); err != nil {
		return fmt.Errorf("failed to create repositories store under specified path: %w", err)
	}
	for _, repo := range append(conf.Repositories, conf.Root) {
		if err := cloneRepo(repo); err != nil {
			return fmt.Errorf("failed to clone repository %s: %w", repo.Name, err)
		}
		if err := updateTrackedRef(repo); err != nil {
			return fmt.Errorf("failed to update repository %s: %w", repo.Name, err)
		}
		if command == CommandSync {
			if err := checkoutSyncBranch(repo); err != nil {
				return err
			}
		}
	}
	updatedFiles := make(map[*config.Repository][]string, len(conf.Repositories))
	for _, syncedRepo := range conf.Repositories {
		for _, file := range conf.SyncFiles {
			rootFilePath := filepath.Join(conf.GetStorePath(), conf.Root.Name, file.Path)
			updated, err := syncRepoFile(conf, command, syncedRepo, file, rootFilePath)
			if err != nil {
				return fmt.Errorf("failed to sync %s repository file: %s: %w", syncedRepo.Name, file.Name, err)
			}
			if updated {
				updatedFiles[syncedRepo] = append(updatedFiles[syncedRepo], file.Path)
			}
		}
	}
	if command == CommandDiff {
		return nil
	}
	if len(updatedFiles) == 0 {
		fmt.Println("No changes to synchronize.")
		return nil
	}
	for repo, files := range updatedFiles {
		commit, err := commitChanges(conf.Root, repo, files)
		if err != nil {
			return fmt.Errorf("failed to commit changes to %s repository: %w", repo.Name, err)
		}
		if err = pushChanges(repo); err != nil {
			return fmt.Errorf("failed to push changes to %s repository: %w", repo.Name, err)
		}
		if err = openPullRequest(repo, commit); err != nil {
			return fmt.Errorf("failed to open pull request for %s repository: %w", repo.Name, err)
		}
	}
	return nil
}

func syncRepoFile(
	conf *config.Config,
	command Command,
	syncedRepo *config.Repository,
	file *config.File,
	rootFilePath string,
) (bool, error) {
	syncedRepoFilePath := filepath.Join(conf.GetStorePath(), syncedRepo.Name, file.Path)
	regexes := make([]string, 0)
	for _, ignore := range getIgnoreRules(conf, ignoreRulesQuery{
		RepoName: syncedRepo.Name,
		FileName: file.Name,
		Regex:    true,
	}) {
		regexes = append(regexes, ignore.Regex...)
	}
	args := make([]string, 0, 10+2*len(regexes))
	args = append(args,
		"-U", "0",
		"--ignore-all-space",
		"--color=always",
		"--label", fmt.Sprintf("%s (synced): %s (%s)", syncedRepo.Name, file.Path, file.Name),
		"--label", fmt.Sprintf("%s (root): %s (%s)", conf.Root.Name, file.Path, file.Name),
	)
	for _, regex := range regexes {
		args = append(args, "-I")
		args = append(args, regex)
	}
	args = append(args,
		syncedRepoFilePath,
		rootFilePath)
	out, err := newCmd().
		SkipErroneousStatus(1).
		Exec("diff", args...)
	if err != nil {
		return false, fmt.Errorf("failed to execute diff command: %w", err)
	}
	if out.Len() == 0 {
		return false, nil
	}
	unifiedFmt, err := diff.ParseDiffOutput(out)
	if err != nil {
		return false, err
	}
	resultHunks := make([]diff.Hunk, 0, len(unifiedFmt.Hunks))
	prompt := command == CommandSync
	for _, hunk := range unifiedFmt.Hunks {
		ignored := getIgnoreRules(conf, ignoreRulesQuery{
			RepoName: syncedRepo.Name,
			FileName: file.Name,
			Hunk:     true,
		})
		if isIgnoredHunk(hunk, ignored) {
			continue
		}
		if !prompt {
			resultHunks = append(resultHunks, hunk)
			continue
		}

		sep := getPrintSeparator(append(hunk.Changes, strings.Split(unifiedFmt.Header, "\n")...))
		fmt.Printf("%[1]s\n%[2]s\n%[3]s%[1]s\n", sep, unifiedFmt.Header, hunk.Original)
		fmt.Print(promptMessage)
		scanner := bufio.NewScanner(os.Stdin)
		for scanner.Scan() {
			switch scanner.Text() {
			case "Y":
				resultHunks = append(resultHunks, hunk)
				prompt = false
			case "y", "yes":
				resultHunks = append(resultHunks, hunk)
			case "n", "no":
			case "i":
				ignoreHunk(conf, syncedRepo, file, hunk)
			case "h":
				fmt.Printf(`Enter one of the following characters:
  - Y (accept all hunks for %s - applies only to %s repository)
  - y (accept the hunk)
  - n (reject the hunk)
  - i (ignore the hunk permanently, an ignore rule will be added to your config file)
  - h (display this help message)
`, file.Path, syncedRepo.URL)
				fmt.Print(promptMessage)
				continue
			default:
				fmt.Println("Invalid input. Please enter Y (all), y (yes), n (no), i (ignore), or h (help).")
				fmt.Print(promptMessage)
				continue
			}
			break
		}
	}
	unifiedFmt.Hunks = resultHunks
	if len(unifiedFmt.Hunks) == 0 {
		return false, nil
	}
	switch command {
	case CommandDiff:
		patch := unifiedFmt.String(true)
		sep := getPrintSeparator(strings.Split(patch, "\n"))
		fmt.Printf("%s\n%s", sep, patch)
		return false, nil
	case CommandSync:
		patch := unifiedFmt.String(false)
		if err = applyPatch(syncedRepoFilePath, patch); err != nil {
			return false, err
		}
	}
	return true, nil
}

func applyPatch(path, patch string) error {
	fmt.Printf("Applying patch to %s\n", path)
	_, err := newCmd().
		SetStdin(bytes.NewBufferString(patch)).
		Exec(
			"patch",
			path,
			"--input=-",
			"--reject-file=-",
			"--silent",
			"--unified",
			"--force",
		)
	if err != nil {
		fmt.Printf("Patch:\n%s\n", patch)
		return fmt.Errorf("failed to apply patch: %w", err)
	}
	return nil
}

type commitDetails struct {
	Title string
	Body  string
}

func commitChanges(root, repo *config.Repository, changedFiles []string) (*commitDetails, error) {
	path := repo.GetPath()
	fmt.Printf("%s: adding changes to the index\n", repo.Name)
	_, err := execCmd(
		"git",
		"-C", path,
		"add",
		"--all",
	)
	if err != nil {
		return nil, fmt.Errorf("failed to add changes to the index: %w", err)
	}
	fmt.Printf("%s: committing changes\n", repo.Name)
	message := commitBaseMessage
	var body strings.Builder
	body.WriteString("Synced the following files:\n\n")
	for _, file := range changedFiles {
		fmt.Fprintf(&body, "- %s\n", file)
	}
	fmt.Fprintf(&body, "\nRoot repository ref: %s\n", strings.TrimSuffix(root.URL, ".git"))
	bodyStr := body.String()
	_, err = execCmd(
		"git",
		"-C", path,
		"commit",
		"-m", message,
		"-m", bodyStr,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to commit changes: %w", err)
	}
	return &commitDetails{
		Title: message,
		Body:  bodyStr,
	}, nil
}

func pushChanges(repo *config.Repository) error {
	path := repo.GetPath()
	fmt.Printf("%s: pushing changes to remote\n", repo.Name)
	_, err := execCmd(
		"git",
		"-C", path,
		"push",
		"--force",
		"-u",
		"origin",
		gitsyncUpdateBranch,
	)
	if err != nil {
		return fmt.Errorf("failed to push changes to remote: %w", err)
	}
	return nil
}

type ghPullRequest struct {
	Title string `json:"title"`
	URL   string `json:"url"`
}

func openPullRequest(repo *config.Repository, commit *commitDetails) error {
	ref := repo.GetRef()
	u, err := url.Parse(repo.URL)
	if err != nil {
		return fmt.Errorf("failed to parse repository URL: %w", err)
	}
	ghRepo := filepath.Join(u.Host, strings.TrimSuffix(u.Path, ".git"))
	out, err := execCmd("gh", "auth", "token")
	if err != nil {
		return fmt.Errorf("failed to get GitHub token: %w", err)
	}
	ghToken := strings.TrimSpace(out.String())
	out, err = newCmd().
		WithEnv("GH_TOKEN", ghToken).
		Exec(
			"gh",
			"-R", ghRepo,
			"pr",
			"list",
			"--search", commitBaseMessage,
			"--json", "title,url",
		)
	if err != nil {
		return fmt.Errorf("failed to list GitHub pull requests: %w", err)
	}
	var prs []ghPullRequest
	if err = json.Unmarshal(out.Bytes(), &prs); err != nil {
		return fmt.Errorf("failed to unmarshal GitHub pull requests list response: %w", err)
	}
	if len(prs) > 0 {
		for _, pr := range prs {
			if pr.Title == commit.Title {
				fmt.Printf("%s: pull request already exists, skipping creation (%s)\n", repo.Name, pr.URL)
				return nil
			}
		}
	}
	fmt.Printf("%s: opening GitHub pull request\n", repo.Name)
	body := commit.Body
	body += fmt.Sprintf("\nPull request generated by [gitsync](%s)", gitsyncURL)
	out, err = newCmd().
		WithEnv("GH_TOKEN", ghToken).
		Exec(
			"gh",
			"-R", ghRepo,
			"pr",
			"create",
			"--title", commit.Title,
			"--body", body,
			"--assignee", "@me",
			// It's vital to remove the "origin/" prefix.
			// Otherwise, the GitHub CLI will fail to create a pull request,
			// as it can only accept a direct branch name.
			"--base", strings.TrimPrefix(ref, "origin/"),
			"--head", gitsyncUpdateBranch,
		)
	if err != nil {
		return fmt.Errorf("failed to push changes to remote: %w", err)
	}
	prURL := strings.TrimSpace(out.String())
	fmt.Printf("%s: pull request URL: %s\n", repo.Name, prURL)
	return nil
}

func cloneRepo(repo *config.Repository) error {
	path := repo.GetPath()
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		return nil
	}
	fmt.Printf("%s: cloning %s into %s\n", repo.Name, repo.URL, path)
	_, err := execCmd(
		"git",
		"clone",
		"--",
		repo.URL,
		path,
	)
	if err != nil {
		return fmt.Errorf("failed to clone repository: %w", err)
	}
	return nil
}

func updateTrackedRef(repo *config.Repository) error {
	path := repo.GetPath()
	ref := repo.GetRef()
	fmt.Printf("%s: updating repository ref (%s)\n", repo.Name, ref)
	_, err := execCmd(
		"git",
		"-C", path,
		"fetch",
		"--force",
		"--all",
	)
	if err != nil {
		return fmt.Errorf("failed to fetch repository objects and refs: %w", err)
	}
	_, err = execCmd(
		"git",
		"-C", path,
		"checkout",
		"--force",
		ref,
	)
	if err != nil {
		return fmt.Errorf("failed to force checkout %s ref: %w", ref, err)
	}
	_, err = execCmd(
		"git",
		"-C", path,
		"reset",
		"--hard",
		ref,
	)
	if err != nil {
		return fmt.Errorf("failed to hard reset repository to %s ref: %w", ref, err)
	}
	return nil
}

func checkoutSyncBranch(repo *config.Repository) error {
	path := repo.GetPath()
	ref := repo.GetRef()
	fmt.Printf("%s: checking out %s branch\n", repo.Name, gitsyncUpdateBranch)
	_, err := execCmd(
		"git",
		"-C", path,
		"checkout",
		"--force",
		"-B",
		gitsyncUpdateBranch,
		ref,
	)
	if err != nil {
		return fmt.Errorf("failed to create/reset gitsync branch: %w", err)
	}
	return nil
}

func getPrintSeparator(strs []string) string {
	maxLineLen := len(slices.MaxFunc(
		strs,
		func(a, b string) int { return cmp.Compare(len(a), len(b)) },
	))
	return strings.Repeat("=", maxLineLen)
}

func checkDependencies() error {
	if _, err := execCmd("git", "--version"); err != nil {
		return errors.New("'git' is required to be installed")
	}
	if _, err := execCmd("gh", "--version"); err != nil {
		return errors.New("'gh' (GitHub CLI) is required to be installed")
	}
	if _, err := execCmd("diff", "--version"); err != nil {
		return errors.New("'diff' (GNU) is required to be installed")
	}
	return nil
}

type ignoreRulesQuery struct {
	RepoName string
	FileName string
	Hunk     bool
	Regex    bool
}

func isIgnoredHunk(hunk diff.Hunk, rules []*config.IgnoreRule) bool {
	for _, rule := range rules {
		for _, ignored := range rule.Hunks {
			if ignored.Equal(hunk) {
				return true
			}
		}
	}
	return false
}

func ignoreHunk(conf *config.Config, repo *config.Repository, file *config.File, hunk diff.Hunk) {
	for _, rule := range conf.Ignore {
		if rule.RepositoryName != nil && *rule.RepositoryName == repo.Name &&
			rule.FileName != nil && *rule.FileName == file.Name {
			rule.Hunks = append(rule.Hunks, hunk)
			return
		}
	}
	conf.Ignore = append(conf.Ignore, &config.IgnoreRule{
		RepositoryName: &repo.Name,
		FileName:       &file.Name,
		Hunks:          []diff.Hunk{hunk},
	})
}

func getIgnoreRules(conf *config.Config, query ignoreRulesQuery) []*config.IgnoreRule {
	if len(conf.Ignore) == 0 {
		return nil
	}
	rules := make([]*config.IgnoreRule, 0)
	for _, ignore := range conf.Ignore {
		if ignore.RepositoryName != nil && *ignore.RepositoryName != query.RepoName {
			continue
		}
		if ignore.FileName != nil && *ignore.FileName != query.FileName {
			continue
		}
		if query.Hunk && ignore.Hunks != nil {
			rules = append(rules, ignore)
		}
		if query.Regex && ignore.Regex != nil {
			rules = append(rules, ignore)
		}
	}
	return rules
}
