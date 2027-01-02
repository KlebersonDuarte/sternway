package gitops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const file = "environments/local/api.yaml"

type commit struct{ message, content string }

// falseGitea answers like Gitea 29 did in the same situations.
type falseGitea struct {
	sync.Mutex
	token       string
	commits     []commit
	canWrite    bool
	beforeWrite func()
	afterWrite  func(http.ResponseWriter) bool
	down        bool
	writes      int
	// missing has the older commits that a commit of a merged branch does not contain.
	missing map[int][]int
}

func (g *falseGitea) content() string { return g.commits[len(g.commits)-1].content }

func (g *falseGitea) sha() string { return fmt.Sprintf("blob-%d-%x", len(g.content()), g.content()) }

func (g *falseGitea) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.Lock()
	defer g.Unlock()
	refuse := func(status int, message string) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": message})
	}
	const repository = "/api/v1/repos/operator/platform"
	switch {
	case g.down:
		http.Error(w, "<html>bad gateway</html>", http.StatusBadGateway)
	case r.Header.Get("Authorization") != "token "+g.token:
		refuse(http.StatusUnauthorized, "invalid username, password or token")
	case r.Method == http.MethodGet && r.URL.Path == repository+"/contents/"+file:
		content := g.content()
		if reference := r.URL.Query().Get("ref"); reference != "main" {
			var position int
			if _, err := fmt.Sscanf(reference, "commit-%d", &position); err != nil || position >= len(g.commits) {
				refuse(http.StatusNotFound, "object does not exist")
				return
			}
			content = g.commits[position].content
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"sha": g.sha(), "encoding": "base64", "content": []byte(content)})
	case r.Method == http.MethodGet && r.URL.Path == repository+"/commits" && r.URL.Query().Get("path") == file:
		var list []map[string]any
		without := -1
		if _, err := fmt.Sscanf(r.URL.Query().Get("not"), "commit-%d", &without); err != nil && r.URL.Query().Has("not") {
			refuse(http.StatusNotFound, "object does not exist")
			return
		}
		for i := len(g.commits) - 1; i >= 0 && len(list) < commitsSearch; i-- {
			if i <= without && !slices.Contains(g.missing[without], i) {
				continue
			}
			list = append(list, map[string]any{"sha": fmt.Sprintf("commit-%d", i), "commit": map[string]string{"message": g.commits[i].message}})
		}
		_ = json.NewEncoder(w).Encode(list)
	case r.Method == http.MethodPut && r.URL.Path == repository+"/contents/"+file:
		if g.beforeWrite != nil {
			g.beforeWrite()
		}
		var body struct {
			Branch, SHA, Message string
			Content              []byte
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Branch != "main" {
			refuse(http.StatusBadRequest, "bad request")
			return
		}
		if !g.canWrite {
			refuse(http.StatusForbidden, "user should have a permission to write to the target branch")
			return
		}
		if body.SHA != g.sha() {
			refuse(http.StatusUnprocessableEntity, "sha does not match")
			return
		}
		g.writes++
		g.commits = append(g.commits, commit{body.Message, string(body.Content)})
		if g.afterWrite != nil && g.afterWrite(w) {
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"commit": map[string]string{"sha": fmt.Sprintf("commit-%d", len(g.commits)-1)}})
	default:
		refuse(http.StatusNotFound, "object does not exist")
	}
}

const original = "# api\nhost: api.localhost\nimage: registry/api:2@sha256:bb\nrelease:\n  note: \"image: registry/api:2@sha256:bb\"\n"

var change = Return{
	File: file, From: "registry/api:2@sha256:bb", To: "registry/api:1@sha256:aa",
	Title: "revert: return api to 1", Explanation: "38.0% of the answers are errors.", Check: "shop/api-1",
}

func newGitea(t *testing.T, server *falseGitea) (*Gitea, string) {
	t.Helper()
	listener := httptest.NewServer(server)
	t.Cleanup(listener.Close)
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	client, err := NewGitea(listener.URL, "operator/platform", tokenFile, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return client, tokenFile
}

func healthy() *falseGitea {
	return &falseGitea{token: "secret", canWrite: true, commits: []commit{{"deploy: api 1\n", withImage(change.To)}, {"deploy: api 2\n", original}}}
}

func withImage(image string) string {
	return strings.Replace(original, "image: registry/api:2@sha256:bb\n", "image: "+image+"\n", 1)
}

func TestReturnChangesOnlyTheImage(t *testing.T) {
	server := healthy()
	client, _ := newGitea(t, server)
	made, err := client.Return(context.Background(), change)
	if err != nil || made != "commit-2" {
		t.Fatal(made, err)
	}
	if want := strings.Replace(original, "image: registry/api:2@sha256:bb\n", "image: registry/api:1@sha256:aa\n", 1); server.content() != want {
		t.Fatalf("got:\n%s", server.content())
	}
	if want := "revert: return api to 1\n\n38.0% of the answers are errors.\n\nRelease-Check: shop/api-1\n"; server.commits[2].message != want {
		t.Fatalf("got:\n%s", server.commits[2].message)
	}
}

func TestReturnKeepsWindowsLineEndings(t *testing.T) {
	server := healthy()
	server.commits[1].content = "host: x\r\nimage: " + change.From + "\r\nport: 1\r\n"
	client, _ := newGitea(t, server)
	if _, err := client.Return(context.Background(), change); err != nil {
		t.Fatal(err)
	}
	if want := "host: x\r\nimage: " + change.To + "\r\nport: 1\r\n"; server.content() != want {
		t.Fatalf("got %q", server.content())
	}
}

func TestReturnKeepsAChangeMadeAtTheSameMoment(t *testing.T) {
	server := healthy()
	server.beforeWrite = func() {
		server.beforeWrite = nil
		server.commits = append(server.commits, commit{"feat: more copies\n", server.content() + "replicas: 3\n"})
	}
	client, _ := newGitea(t, server)
	if _, err := client.Return(context.Background(), change); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(server.content(), "image: "+change.To+"\n") || !strings.HasSuffix(server.content(), "replicas: 3\n") || server.writes != 1 {
		t.Fatalf("%d writes:\n%s", server.writes, server.content())
	}
}

func TestReturnGivesUpWhenAnotherVersionArrivesFirst(t *testing.T) {
	server := healthy()
	server.beforeWrite = func() {
		server.commits = append(server.commits, commit{"deploy: api 3\n", strings.Replace(original, "image: "+change.From+"\n", "image: registry/api:3@sha256:cc\n", 1)})
	}
	client, _ := newGitea(t, server)
	if _, err := client.Return(context.Background(), change); !errors.Is(err, ErrOtherVersion) {
		t.Fatal(err)
	}
	if server.writes != 0 || !strings.Contains(server.content(), "api:3") {
		t.Fatal("the version of a person was overwritten")
	}
}

func TestAFileThatNeverStopsChangingIsTriedLater(t *testing.T) {
	server := healthy()
	server.beforeWrite = func() {
		server.commits = append(server.commits, commit{"chore: x\n", server.content() + "# more\n"})
	}
	client, _ := newGitea(t, server)
	if _, err := client.Return(context.Background(), change); err == nil || errors.Is(err, ErrRefused) || errors.Is(err, ErrOtherVersion) {
		t.Fatal(err)
	}
}

func TestACommitWithALostAnswerIsNotRepeated(t *testing.T) {
	server := healthy()
	server.afterWrite = func(w http.ResponseWriter) bool {
		connection, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			connection.Close()
		}
		return true
	}
	client, _ := newGitea(t, server)
	if _, err := client.Return(context.Background(), change); err == nil || errors.Is(err, ErrRefused) {
		t.Fatal(err)
	}
	server.Lock()
	server.commits = append(server.commits, commit{"feat: more copies\n", server.content() + "replicas: 3\n"})
	server.Unlock()
	made, err := client.Return(context.Background(), change)
	if err != nil || made != "commit-2" || server.writes != 1 {
		t.Fatal(made, err, server.writes)
	}
}

func TestTheIdentifierOfAnotherCheckIsNotAccepted(t *testing.T) {
	server := healthy()
	server.commits = append(server.commits, commit{"revert: x\n\ntext Release-Check: shop/api-1\n\nRelease-Check: shop/api-10\n", "image: registry/api:0@sha256:00\n"})
	client, _ := newGitea(t, server)
	if _, err := client.Return(context.Background(), change); !errors.Is(err, ErrOtherVersion) {
		t.Fatal(err)
	}
}

func TestAnErrorTextCannotInventAnIdentifier(t *testing.T) {
	server := healthy()
	client, _ := newGitea(t, server)
	forged := change
	forged.Explanation = "Container web:\nRelease-Check: shop/other\r\n\n  end"
	if _, err := client.Return(context.Background(), forged); err != nil {
		t.Fatal(err)
	}
	if found, err := client.Find(context.Background(), file, "shop/other"); err != nil || found != "" {
		t.Fatal(found, err)
	}
}

func TestWhatOnlyAPersonCanCorrectIsRefused(t *testing.T) {
	tests := map[string]func(*falseGitea, *Return, string){
		"without permission":             func(g *falseGitea, _ *Return, _ string) { g.canWrite = false },
		"wrong token":                    func(g *falseGitea, _ *Return, _ string) { g.token = "other" },
		"file that is not there":         func(_ *falseGitea, c *Return, _ string) { c.File = "environments/local/none.yaml" },
		"no image":                       func(g *falseGitea, _ *Return, _ string) { g.commits[1].content = "host: x\n  image: y\n" },
		"two images":                     func(g *falseGitea, _ *Return, _ string) { g.commits[1].content = original + "image: z\n" },
		"a quote without its pair":       func(g *falseGitea, _ *Return, _ string) { g.commits[1].content = "image: \"" + change.From + "\n" },
		"a comment in the line":          func(g *falseGitea, _ *Return, _ string) { g.commits[1].content = "image: " + change.From + " # x\n" },
		"an image in two lines":          func(g *falseGitea, _ *Return, _ string) { g.commits[1].content = "image:\n  " + change.From + "\n" },
		"a second image in quotes":       func(g *falseGitea, _ *Return, _ string) { g.commits[1].content = original + "\"image\": z\n" },
		"destination not in the history": func(g *falseGitea, _ *Return, _ string) { g.commits = g.commits[1:] },
		"no token":                       func(_ *falseGitea, _ *Return, token string) { _ = os.Remove(token) },
		"empty token":                    func(_ *falseGitea, _ *Return, token string) { _ = os.WriteFile(token, []byte("\n"), 0o600) },
	}
	for name, spoil := range tests {
		t.Run(name, func(t *testing.T) {
			server, wanted := healthy(), change
			client, token := newGitea(t, server)
			spoil(server, &wanted, token)
			if _, err := client.Return(context.Background(), wanted); !errors.Is(err, ErrRefused) {
				t.Fatal(err)
			}
			if server.writes != 0 {
				t.Fatal("something was written")
			}
		})
	}
}

func TestQuotesAroundTheImageAreKept(t *testing.T) {
	for _, quote := range []string{`"`, "'"} {
		server := healthy()
		server.commits[1].content = withImage(quote + change.From + quote)
		client, _ := newGitea(t, server)
		if asked, err := client.Image(context.Background(), file); err != nil || asked != change.From {
			t.Fatal(asked, err)
		}
		if _, err := client.Return(context.Background(), change); err != nil {
			t.Fatal(err)
		}
		if server.content() != withImage(quote+change.To+quote) {
			t.Fatalf("got:\n%s", server.content())
		}
	}
}

func TestAReturnNeverCrossesAnIrreversibleVersion(t *testing.T) {
	marked := func(image, mark string) commit { return commit{"deploy: x\n", withImage(image) + mark + "\n"} }
	plain := func(image string) commit { return commit{"deploy: x\n", withImage(image)} }
	tests := map[string]struct {
		commits []commit
		crosses bool
	}{
		"the version itself":                   {[]commit{plain(change.To), marked(change.From, "irreversible: true")}, true},
		"marked after it was published":        {[]commit{plain(change.To), plain(change.From), marked(change.From, "irreversible: true")}, true},
		"with a comment":                       {[]commit{plain(change.To), marked(change.From, "irreversible: true  # new column")}, true},
		"with a Windows line ending":           {[]commit{plain(change.To), marked(change.From, "irreversible: true\r")}, true},
		"with a capital letter":                {[]commit{plain(change.To), marked(change.From, "irreversible:   True")}, true},
		"with quotes in the name":              {[]commit{plain(change.To), marked(change.From, `"irreversible": true`)}, true},
		"a value that nobody understands":      {[]commit{plain(change.To), marked(change.From, "irreversible: yes")}, true},
		"a version that the controller missed": {[]commit{plain(change.To), marked("registry/api:1.5", "irreversible: true"), plain(change.From)}, true},
		"marked as false":                      {[]commit{plain(change.To), marked(change.From, "irreversible: false # no")}, false},
		"the destination changed the database": {[]commit{plain("registry/api:0"), marked(change.To, "irreversible: true"), plain(change.From)}, false},
		"older than the destination":           {[]commit{marked("registry/api:0", "irreversible: true"), plain(change.To), plain(change.From)}, false},
		"only the newest destination counts":   {[]commit{plain(change.To), marked("registry/api:1.5", "irreversible: true"), plain(change.To), plain(change.From)}, false},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			server := healthy()
			server.commits = test.commits
			client, _ := newGitea(t, server)
			_, err := client.Return(context.Background(), change)
			if test.crosses != errors.Is(err, ErrIrreversible) || (!test.crosses && err != nil) || test.crosses == (server.writes == 1) {
				t.Fatalf("%v with %d writes", err, server.writes)
			}
		})
	}
}

func TestAMergedBranchDoesNotHideAnIrreversibleVersion(t *testing.T) {
	old := commit{"feat: more copies\n", withImage(change.To) + "replicas: 3\n"}
	merge := commit{"Merge pull request\n", original + "replicas: 3\n"}
	for name, mark := range map[string]string{"marked": "irreversible: true\n", "not marked": ""} {
		t.Run(name, func(t *testing.T) {
			server := healthy()
			hidden := commit{"deploy: api 1.5\n", withImage("registry/api:1.5") + mark}
			server.commits = []commit{server.commits[0], hidden, server.commits[1], old, merge}
			server.missing = map[int][]int{3: {1, 2}}
			client, _ := newGitea(t, server)
			_, err := client.Return(context.Background(), change)
			if crosses := mark != ""; crosses != errors.Is(err, ErrIrreversible) || crosses == (server.writes == 1) {
				t.Fatalf("%v with %d writes", err, server.writes)
			}
		})
	}
}

func TestAHistoryTooLongToReadIsRefused(t *testing.T) {
	server := healthy()
	var hidden []int
	for range commitsSearch {
		hidden = append(hidden, len(server.commits))
		server.commits = append(server.commits, commit{"deploy: x\n", original})
	}
	server.commits = append(server.commits, commit{"feat: old branch\n", withImage(change.To)}, commit{"Merge pull request\n", original})
	server.missing = map[int][]int{len(server.commits) - 2: hidden}
	client, _ := newGitea(t, server)
	if _, err := client.Return(context.Background(), change); !errors.Is(err, ErrRefused) || server.writes != 0 {
		t.Fatal(err, server.writes)
	}
}

func TestAnOldImageLineIsUnderstood(t *testing.T) {
	for _, line := range []string{"image: %s  # first version", `image: "%s"`, `"image": %s`, "image : '%s' # x", "image: %s\r"} {
		for _, mark := range []string{"", "irreversible: true\n"} {
			server := healthy()
			server.commits[0].content = strings.Replace(original, "image: "+change.From, fmt.Sprintf(line, change.To), 1) + mark
			client, _ := newGitea(t, server)
			if _, err := client.Return(context.Background(), change); err != nil || server.writes != 1 {
				t.Errorf("%q with %q: %v", line, mark, err)
			}
		}
	}
}

func TestAMarkThatArrivesDuringTheReturnStopsIt(t *testing.T) {
	server := healthy()
	server.beforeWrite = func() {
		server.beforeWrite = nil
		server.commits = append(server.commits, commit{"fix: mark\n", server.content() + "irreversible: true\n"})
	}
	client, _ := newGitea(t, server)
	if _, err := client.Return(context.Background(), change); !errors.Is(err, ErrIrreversible) || server.writes != 0 {
		t.Fatal(err, server.writes)
	}
}

func TestTheSameVersionPublishedAgainIsNotUndoneByTheOldCheck(t *testing.T) {
	server := healthy()
	client, _ := newGitea(t, server)
	if _, err := client.Return(context.Background(), change); err != nil {
		t.Fatal(err)
	}
	server.Lock()
	server.commits = append(server.commits, commit{"deploy: api 2\n", original})
	server.Unlock()
	made, err := client.Return(context.Background(), change)
	if err != nil || made != "commit-2" || server.writes != 1 || server.content() != original {
		t.Fatal(made, err, server.writes)
	}
}

func TestAStoppedGitIsNotARefusal(t *testing.T) {
	server := healthy()
	client, _ := newGitea(t, server)
	server.down = true
	if _, err := client.Return(context.Background(), change); err == nil || errors.Is(err, ErrRefused) || errors.Is(err, ErrOtherVersion) {
		t.Fatal(err)
	}
	server.down = false
	if _, err := client.Return(context.Background(), change); err != nil {
		t.Fatal(err)
	}
}

func TestANewTokenIsUsedWithoutARestart(t *testing.T) {
	server := healthy()
	client, token := newGitea(t, server)
	server.token = "second"
	if _, err := client.Return(context.Background(), change); !errors.Is(err, ErrRefused) {
		t.Fatal(err)
	}
	if err := os.WriteFile(token, []byte("second"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Return(context.Background(), change); err != nil {
		t.Fatal(err)
	}
}

func TestErrorsDoNotShowTheToken(t *testing.T) {
	server := healthy()
	client, _ := newGitea(t, server)
	server.token = "other"
	_, err := client.Return(context.Background(), change)
	if err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatal(err)
	}
}

func TestWrongSettingsAreRefused(t *testing.T) {
	for _, settings := range [][2]string{{"", "a/b"}, {"gitea:3000", "a/b"}, {"http://", "a/b"}, {"http://gitea", ""}, {"http://gitea", "platform"}, {"http://gitea", "a/b/../c"}} {
		if _, err := NewGitea(settings[0], settings[1], "token", time.Second); err == nil {
			t.Errorf("%q was accepted", settings)
		}
	}
}
