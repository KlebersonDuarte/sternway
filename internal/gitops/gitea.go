package gitops

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	branch        = "main"
	attempts      = 3
	commitsSearch = 50
	largestBody   = 4 << 20
	trailer       = "Release-Check: "
)

var (
	// ErrOtherVersion means that Git no longer asks for the version that would be undone.
	ErrOtherVersion = errors.New("Git already asks for another version")
	// ErrRefused means that trying again only helps after a person corrects something.
	ErrRefused = errors.New("Git refused the return")
	// ErrIrreversible means that a version after the destination changed the database.
	ErrIrreversible = errors.New("a version after the destination is marked as irreversible")

	errChanged = errors.New("the file changed at the same moment")

	repositoryName = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	imageKey       = regexp.MustCompile(`(?m)^["']?image["']?[ \t]*:`)
	imageLine      = regexp.MustCompile(`(?m)^image:[ \t]*(?:"([^"'\s]+)"|'([^"'\s]+)'|([^"'\s]+))[ \t]*\r?$`)
	// imageLineRead also accepts what Argo CD accepted in the past, such as a comment, because an old file is never written.
	imageLineRead = regexp.MustCompile(`(?m)^["']?image["']?[ \t]*:[ \t]*["']?([^"'\s]+)["']?[ \t]*(?:[ \t]#.*)?\r?$`)
	irreversible  = regexp.MustCompile(`(?m)^["']?irreversible["']?[ \t]*:[ \t]*([^\s#]*)`)
)

type Return struct {
	File        string
	From        string
	To          string
	Title       string
	Explanation string
	Check       string
}

type Gitea struct {
	address   string
	tokenFile string
	client    *http.Client
}

func NewGitea(address, repository, tokenFile string, timeout time.Duration) (*Gitea, error) {
	parsed, err := url.Parse(address)
	if err != nil || parsed.Scheme != "http" || parsed.Host == "" {
		return nil, errors.New("the address of Git must be like http://address:port")
	}
	if !repositoryName.MatchString(repository) {
		return nil, errors.New("the repository must be like owner/name")
	}
	return &Gitea{
		address:   strings.TrimRight(address, "/") + "/api/v1/repos/" + repository,
		tokenFile: tokenFile,
		client:    &http.Client{Timeout: timeout},
	}, nil
}

// Return answers the commit that undid the version, even when an earlier attempt made it.
func (g *Gitea) Return(ctx context.Context, change Return) (string, error) {
	for range attempts {
		made, err := g.Find(ctx, change.File, change.Check)
		if err != nil || made != "" {
			return made, err
		}
		file, err := g.read(ctx, change.File, branch)
		if err != nil {
			return "", err
		}
		start, end, err := imageIn(file.Content)
		if err != nil {
			return "", fmt.Errorf("%w in %s", err, change.File)
		}
		if string(file.Content[start:end]) != change.From {
			return "", ErrOtherVersion
		}
		if err := g.canReach(ctx, change); err != nil {
			return "", err
		}
		changed := slices.Concat(file.Content[:start], []byte(change.To), file.Content[end:])
		commit, err := g.write(ctx, change, file.SHA, changed)
		if !errors.Is(err, errChanged) {
			return commit, err
		}
	}
	return "", errChanged
}

// Image answers the version that Git asks for now.
func (g *Gitea) Image(ctx context.Context, path string) (string, error) {
	file, err := g.read(ctx, path, branch)
	if err != nil {
		return "", err
	}
	start, end, err := imageIn(file.Content)
	if err != nil {
		return "", fmt.Errorf("%w in %s", err, path)
	}
	return string(file.Content[start:end]), nil
}

// canReach reads the history because a version may have changed the database while the controller was stopped.
func (g *Gitea) canReach(ctx context.Context, change Return) error {
	commits, err := g.history(ctx, change.File, "")
	if err != nil {
		return err
	}
	for position, commit := range commits {
		file, err := g.read(ctx, change.File, commit.SHA)
		if err != nil {
			return err
		}
		if hadImage(file.Content, change.To) {
			return g.checkOtherBranches(ctx, change.File, commit.SHA, commits[:position])
		}
		if changesDatabase(file.Content) {
			return ErrIrreversible
		}
	}
	return fmt.Errorf("%w: the last %d changes of %s do not have the version to return to", ErrRefused, len(commits), change.File)
}

// checkOtherBranches reads what the destination does not contain, because after a merge the order of the dates hides it.
func (g *Gitea) checkOtherBranches(ctx context.Context, path, destination string, seen []storedCommit) error {
	commits, err := g.history(ctx, path, destination)
	if err != nil {
		return err
	}
	if len(commits) >= commitsSearch {
		return fmt.Errorf("%w: %s changed too many times after the version to return to", ErrRefused, path)
	}
	for _, commit := range commits {
		if slices.ContainsFunc(seen, func(other storedCommit) bool { return other.SHA == commit.SHA }) {
			continue
		}
		file, err := g.read(ctx, path, commit.SHA)
		if err != nil {
			return err
		}
		if changesDatabase(file.Content) {
			return ErrIrreversible
		}
	}
	return nil
}

func hadImage(content []byte, image string) bool {
	lines := imageLineRead.FindAllSubmatch(content, -1)
	return len(lines) == 1 && string(lines[0][1]) == image
}

func imageIn(content []byte) (start, end int, err error) {
	lines := imageLine.FindAllSubmatchIndex(content, -1)
	if keys := imageKey.FindAllIndex(content, -1); len(lines) != 1 || len(keys) != 1 {
		return 0, 0, fmt.Errorf("%w: there must be one simple line with the image, and %d of %d are", ErrRefused, len(lines), len(keys))
	}
	for group := 2; group < len(lines[0]); group += 2 {
		if lines[0][group] >= 0 {
			start, end = lines[0][group], lines[0][group+1]
		}
	}
	return start, end, nil
}

// changesDatabase treats every value that is not clearly false as a mark, because a wrong return can lose data.
func changesDatabase(content []byte) bool {
	for _, mark := range irreversible.FindAllSubmatch(content, -1) {
		if !strings.EqualFold(string(mark[1]), "false") {
			return true
		}
	}
	return false
}

// Find answers an empty text when no commit carries the check.
func (g *Gitea) Find(ctx context.Context, file, check string) (string, error) {
	commits, err := g.history(ctx, file, "")
	if err != nil {
		return "", err
	}
	for _, commit := range commits {
		if slices.Contains(strings.Split(commit.Commit.Message, "\n"), trailer+check) {
			return commit.SHA, nil
		}
	}
	return "", nil
}

type storedCommit struct {
	SHA    string `json:"sha"`
	Commit struct {
		Message string `json:"message"`
	} `json:"commit"`
}

// history leaves out the commits that the one in without contains.
func (g *Gitea) history(ctx context.Context, file, without string) ([]storedCommit, error) {
	query := url.Values{"sha": {branch}, "path": {file}, "limit": {fmt.Sprint(commitsSearch)}, "stat": {"false"}, "files": {"false"}, "verification": {"false"}}
	if without != "" {
		query.Set("not", without)
	}
	var commits []storedCommit
	_, err := g.call(ctx, http.MethodGet, "/commits?"+query.Encode(), nil, &commits)
	return commits, err
}

type storedFile struct {
	SHA     string `json:"sha"`
	Content []byte `json:"content"`
}

func (g *Gitea) read(ctx context.Context, file, reference string) (storedFile, error) {
	var stored storedFile
	_, err := g.call(ctx, http.MethodGet, contentsOf(file)+"?ref="+url.QueryEscape(reference), nil, &stored)
	return stored, err
}

func (g *Gitea) write(ctx context.Context, change Return, sha string, content []byte) (string, error) {
	message := fmt.Sprintf("%s\n\n%s\n\n%s%s\n", oneLine(change.Title), oneLine(change.Explanation), trailer, change.Check)
	var answer struct {
		Commit struct {
			SHA string `json:"sha"`
		} `json:"commit"`
	}
	status, err := g.call(ctx, http.MethodPut, contentsOf(change.File), map[string]any{
		"branch": branch, "sha": sha, "content": content, "message": message,
	}, &answer)
	if status == http.StatusConflict || status == http.StatusUnprocessableEntity {
		return "", errChanged
	}
	if err == nil && answer.Commit.SHA == "" {
		err = errors.New("Git accepted the return without saying the commit")
	}
	return answer.Commit.SHA, err
}

func (g *Gitea) call(ctx context.Context, method, path string, body, answer any) (int, error) {
	token, err := os.ReadFile(g.tokenFile)
	if err != nil || len(bytes.TrimSpace(token)) == 0 {
		return 0, fmt.Errorf("%w: the controller has no token", ErrRefused)
	}
	sent, err := json.Marshal(body)
	if err != nil {
		return 0, err
	}
	request, err := http.NewRequestWithContext(ctx, method, g.address+path, bytes.NewReader(sent))
	if err != nil {
		return 0, err
	}
	request.Header.Set("Authorization", "token "+string(bytes.TrimSpace(token)))
	request.Header.Set("Content-Type", "application/json")
	response, err := g.client.Do(request)
	if err != nil {
		return 0, fmt.Errorf("Git did not answer: %w", err)
	}
	defer response.Body.Close()
	received, err := io.ReadAll(io.LimitReader(response.Body, largestBody))
	if err != nil {
		return 0, fmt.Errorf("the answer of Git was interrupted: %w", err)
	}

	switch status := response.StatusCode; {
	case status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusNotFound:
		return status, fmt.Errorf("%w: answer %d, %s", ErrRefused, status, explanation(received))
	case status >= 300:
		return status, fmt.Errorf("Git answered %d, %s", status, explanation(received))
	}
	if err := json.Unmarshal(received, answer); err != nil {
		return response.StatusCode, errors.New("Git answered something that is not JSON")
	}
	return response.StatusCode, nil
}

func contentsOf(file string) string {
	return "/contents/" + (&url.URL{Path: file}).EscapedPath()
}

func explanation(body []byte) string {
	var answer struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &answer) != nil || answer.Message == "" {
		return "without an explanation"
	}
	return oneLine(answer.Message)
}

func oneLine(text string) string { return strings.Join(strings.Fields(text), " ") }
