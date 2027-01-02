package evidence

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

var (
	names    = Names{Requests: "http_requests_total", StatusLabel: "status", Duration: "duration_bucket"}
	started  = time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	approved = Version{Application: "api", Version: "1.0.0", Digest: "aaaaaaa"}
	asked    = Question{
		Names:       names,
		Version:     Version{Application: "api", Version: "1.1.0", Digest: "1234567"},
		SinceStart:  90 * time.Second,
		SinceLast:   15 * time.Second,
		Approved:    &approved,
		ApprovedEnd: started,
		Enough:      50,
	}
)

type numbers struct {
	copies, requests, errors, time95, errorsBefore, time95Before string
	unlabeled, errorsAtTheEnd, requestsAtTheEnd                  string
	requestsIn                                                   map[string]string
}

func healthy() numbers {
	return numbers{copies: "2", requests: "450.4", errors: "0", time95: "0.042", errorsBefore: "1.5", time95Before: "0.04"}
}

func prometheusWith(t *testing.T, answers numbers, seen *[]string) *Prometheus {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query, before := r.PostFormValue("query"), r.PostFormValue("time") != ""
		if seen != nil {
			*seen = append(*seen, r.PostFormValue("time")+" "+query)
		}
		value := answers.requests
		switch {
		case strings.HasPrefix(query, "count("):
			value = answers.copies
		case strings.HasPrefix(query, "100 *") && before && strings.Contains(query, "[15s]") && answers.errorsAtTheEnd != "":
			value = answers.errorsAtTheEnd
		case strings.HasPrefix(query, "100 *") && before:
			value = answers.errorsBefore
		case strings.HasPrefix(query, "100 *"):
			value = answers.errors
		case strings.HasPrefix(query, "histogram") && before:
			value = answers.time95Before
		case strings.HasPrefix(query, "histogram"):
			value = answers.time95
		case before:
			value = answers.requestsAtTheEnd
		case !strings.Contains(query, `status!=""`):
			value = answers.unlabeled
		default:
			for window, requests := range answers.requestsIn {
				if strings.Contains(query, "["+window+"]") {
					value = requests
				}
			}
		}
		if value == "" {
			fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[]}}`)
			return
		}
		fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1,%q]}]}}`, value)
	}))
	t.Cleanup(server.Close)
	return connect(t, server.URL)
}

func connect(t *testing.T, address string) *Prometheus {
	t.Helper()
	prometheus, err := NewPrometheus(address, 200*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	return prometheus
}

func TestReadsTheNumbersOfOneVersion(t *testing.T) {
	var seen []string
	evidence, err := prometheusWith(t, healthy(), &seen).Read(context.Background(), asked)
	if err != nil || evidence == nil {
		t.Fatal(evidence, err)
	}
	if evidence.Requests != 450.4 || evidence.Now.ErrorPercent != 0 || evidence.Now.Time95 != 42*time.Millisecond ||
		evidence.Before.ErrorPercent != 1.5 || evidence.Before.Time95 != 40*time.Millisecond {
		t.Fatalf("%+v %+v", evidence, evidence.Before)
	}
	for _, query := range seen {
		old := strings.HasPrefix(query, fmt.Sprint(started.Unix()))
		if old != strings.Contains(query, `version="1.0.0", digest="aaaaaaa"`) || old == strings.Contains(query, `version="1.1.0", digest="1234567"`) {
			t.Fatalf("a question mixes the versions: %s", query)
		}
	}
	if !strings.Contains(seen[1], "[90s]") || !strings.Contains(seen[3], "[15s]") || !strings.Contains(seen[5], "[120s]") {
		t.Fatalf("wrong windows: %q", seen)
	}
}

func TestFewRecentRequestsAreJudgedInALongerWindow(t *testing.T) {
	question := asked
	question.SinceStart, question.SinceWarm = 4*time.Minute, 3*time.Minute
	tests := map[string]struct {
		requestsIn map[string]string
		window     string
		withWarmUp bool
	}{
		"enough in the last seconds":   {map[string]string{"15s": "75"}, "[15s]", false},
		"enough in the last minute":    {map[string]string{"15s": "5", "30s": "10", "60s": "20"}, "[60s]", false},
		"enough since it is warm":      {map[string]string{"15s": "3", "30s": "6", "60s": "12", "120s": "19", "180s": "36"}, "[180s]", false},
		"enough only since it started": {map[string]string{"15s": "3", "30s": "6", "60s": "12", "120s": "15", "180s": "19"}, "[240s]", true},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			var seen []string
			answers := healthy()
			answers.requestsIn = test.requestsIn
			evidence, err := prometheusWith(t, answers, &seen).Read(context.Background(), question)
			if err != nil || evidence == nil || evidence.WithWarmUp != test.withWarmUp {
				t.Fatalf("%+v %v", evidence, err)
			}
			for _, query := range seen {
				if strings.HasPrefix(query, " histogram") && !strings.Contains(query, test.window) {
					t.Fatalf("the numbers are from another window: %s", query)
				}
			}
		})
	}
}

func TestAWrongLabelOfTheStatusIsNeverZeroErrors(t *testing.T) {
	answers := healthy()
	answers.requests, answers.unlabeled = "", "450"
	evidence, err := prometheusWith(t, answers, nil).Read(context.Background(), asked)
	if evidence != nil || err == nil || !strings.Contains(err.Error(), `"status"`) {
		t.Fatalf("%+v %v", evidence, err)
	}
}

func TestAFailureThatStartedInTheLastMomentsIsSeen(t *testing.T) {
	answers := healthy()
	answers.requestsAtTheEnd, answers.errorsAtTheEnd = "75", "66"
	evidence, err := prometheusWith(t, answers, nil).Read(context.Background(), asked)
	if err != nil || evidence.Before.ErrorPercent != 66 {
		t.Fatalf("%+v %v", evidence, err)
	}
	answers.requestsAtTheEnd = "3"
	if evidence, err = prometheusWith(t, answers, nil).Read(context.Background(), asked); err != nil || evidence.Before.ErrorPercent != 1.5 {
		t.Fatalf("three requests were used as a percentage: %+v %v", evidence, err)
	}
}

func TestMissingNumbersAreNeverZeroErrors(t *testing.T) {
	tests := map[string]func(*numbers){
		"no copy is measured":    func(n *numbers) { n.copies = "" },
		"errors are not known":   func(n *numbers) { n.errors = "" },
		"errors are not numbers": func(n *numbers) { n.errors = "NaN" },
		"time is infinite":       func(n *numbers) { n.time95 = "+Inf" },
		"time is not a number":   func(n *numbers) { n.time95 = "NaN" },
		"negative":               func(n *numbers) { n.errors = "-1" },
	}
	for name, change := range tests {
		t.Run(name, func(t *testing.T) {
			answers := healthy()
			change(&answers)
			if evidence, err := prometheusWith(t, answers, nil).Read(context.Background(), asked); err != nil || evidence != nil {
				t.Fatalf("got %+v and %v, want no evidence", evidence, err)
			}
		})
	}
}

func TestACopyWithoutRequestsIsMeasuredAsZeroRequests(t *testing.T) {
	for _, requests := range []string{"", "0"} {
		answers := healthy()
		answers.requests = requests
		evidence, err := prometheusWith(t, answers, nil).Read(context.Background(), asked)
		if err != nil || evidence == nil || evidence.Requests != 0 {
			t.Fatalf("with %q got %+v and %v", requests, evidence, err)
		}
	}
}

func TestWithoutAnApprovedVersionThereIsNoComparison(t *testing.T) {
	question := asked
	question.Approved = nil
	evidence, err := prometheusWith(t, healthy(), nil).Read(context.Background(), question)
	if err != nil || evidence == nil || evidence.Before != nil {
		t.Fatal(evidence, err)
	}
	answers := healthy()
	answers.errorsBefore = ""
	if evidence, err = prometheusWith(t, answers, nil).Read(context.Background(), asked); err != nil || evidence == nil || evidence.Before != nil {
		t.Fatal(evidence, err)
	}
}

func TestBadAnswersAreErrors(t *testing.T) {
	tests := map[string]http.HandlerFunc{
		"error in the query": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"status":"error","error":"parse error"}`)
		},
		"starting":   func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "Service Unavailable", 503) },
		"other page": func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "<html>") },
		"two series": func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprint(w, `{"status":"success","data":{"result":[{"value":[1,"1"]},{"value":[1,"2"]}]}}`)
		},
		"slow": func(_ http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(time.Second):
			}
		},
	}
	for name, answer := range tests {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(answer)
			defer server.Close()
			if evidence, err := connect(t, server.URL).Read(context.Background(), asked); err == nil || evidence != nil {
				t.Fatalf("got %+v and %v, want an error", evidence, err)
			}
		})
	}
	if _, err := connect(t, "http://127.0.0.1:1").Read(context.Background(), asked); err == nil {
		t.Fatal("a stopped Prometheus must be an error")
	}
	if _, err := NewPrometheus("prometheus:9090", time.Second); err == nil {
		t.Fatal("an address without http must be refused")
	}
}
