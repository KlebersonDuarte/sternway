package evidence

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/KlebersonDuarte/Sternway/internal/verdict"
)

const (
	freshness    = 30 * time.Second
	beforeWindow = 2 * time.Minute
	lastMoments  = 15 * time.Second
	enoughToTell = 20
	largestBody  = 1 << 20
)

type Names struct {
	Requests    string
	StatusLabel string
	Duration    string
}

type Version struct {
	Application string
	Version     string
	Digest      string
}

type Question struct {
	Names       Names
	Version     Version
	SinceStart  time.Duration
	SinceLast   time.Duration
	SinceWarm   time.Duration
	SinceBad    time.Duration
	Enough      float64
	Approved    *Version
	ApprovedEnd time.Time
}

type Prometheus struct {
	address string
	client  *http.Client
}

func NewPrometheus(address string, timeout time.Duration) (*Prometheus, error) {
	parsed, err := url.Parse(address)
	if err != nil || parsed.Scheme != "http" || parsed.Host == "" {
		return nil, errors.New("the address of Prometheus must be like http://address:port")
	}
	return &Prometheus{address: strings.TrimRight(address, "/"), client: &http.Client{Timeout: timeout}}, nil
}

// Read returns nil without an error when Prometheus answers but has no numbers of the version.
func (p *Prometheus) Read(ctx context.Context, question Question) (*verdict.Evidence, error) {
	selector := question.Version.selector()
	now := time.Time{}
	copies, err := p.query(ctx, fmt.Sprintf(`count(timestamp(up{%[1]s}) > time() - %[2]d and up{%[1]s} == 1)`, selector, int(freshness.Seconds())), now)
	if err != nil || copies == nil {
		return nil, err
	}
	requests, err := p.count(ctx, question.Names, selector, question.SinceStart, now)
	if err != nil {
		return nil, err
	}
	if requests == 0 {
		return p.noRequests(ctx, question, selector)
	}
	window, err := p.window(ctx, question, selector)
	if err != nil {
		return nil, err
	}
	recent, err := p.measure(ctx, question.Names, selector, window, now)
	if err != nil || recent == nil {
		return nil, err
	}
	evidence := &verdict.Evidence{Requests: requests, Now: *recent, Window: window, WithWarmUp: window > question.SinceWarm && window != question.SinceLast}
	if window > question.SinceLast {
		whole, err := p.errorPercent(ctx, question.Names, selector, max(window, question.SinceWarm), now)
		if err != nil || whole == nil {
			return nil, err
		}
		evidence.WholeErrorPercent = *whole
	}
	if question.Approved != nil {
		if evidence.Before, err = p.before(ctx, question); err != nil {
			return nil, err
		}
	}
	return evidence, nil
}

// noRequests answers no evidence when there are requests without the label of the status, because their errors cannot be seen.
func (p *Prometheus) noRequests(ctx context.Context, question Question, selector string) (*verdict.Evidence, error) {
	unlabeled, err := p.query(ctx, fmt.Sprintf(`sum(increase(%s{%s}[%s]))`, question.Names.Requests, selector, seconds(question.SinceStart)), time.Time{})
	if err != nil {
		return nil, err
	}
	if unlabeled != nil && *unlabeled > 0 {
		return nil, fmt.Errorf("the requests do not have the label %q", question.Names.StatusLabel)
	}
	return &verdict.Evidence{}, nil
}

// window is the shortest one with enough requests, because one error in three is not a percentage.
func (p *Prometheus) window(ctx context.Context, question Question, selector string) (time.Duration, error) {
	windows := question.windows()
	counted := make([]float64, len(windows))
	for i, window := range windows {
		requests, err := p.count(ctx, question.Names, selector, window, time.Time{})
		if err != nil {
			return 0, err
		}
		if requests >= enoughToTell {
			return window, nil
		}
		counted[i] = requests
	}
	for i, requests := range counted {
		if requests >= question.Enough {
			return windows[i], nil
		}
	}
	return question.SinceStart, nil
}

func (q Question) windows() []time.Duration {
	var windows []time.Duration
	for window := q.SinceLast; window > 0 && window < q.SinceStart; window *= 2 {
		windows = append(windows, window)
	}
	for _, window := range []time.Duration{q.SinceWarm, q.SinceBad} {
		if window > q.SinceLast {
			windows = append(windows, window)
		}
	}
	slices.Sort(windows)
	return slices.Compact(windows)
}

// before also looks at the last moments of the approved version, because a failure from outside may have started in them.
func (p *Prometheus) before(ctx context.Context, question Question) (*verdict.Measurement, error) {
	selector := question.Approved.selector()
	before, err := p.measure(ctx, question.Names, selector, beforeWindow, question.ApprovedEnd)
	if err != nil || before == nil {
		return nil, err
	}
	requests, err := p.count(ctx, question.Names, selector, lastMoments, question.ApprovedEnd)
	if err != nil || requests < enoughToTell {
		return before, err
	}
	end, err := p.measure(ctx, question.Names, selector, lastMoments, question.ApprovedEnd)
	if err != nil || end == nil {
		return before, err
	}
	return &verdict.Measurement{ErrorPercent: max(before.ErrorPercent, end.ErrorPercent), Time95: max(before.Time95, end.Time95)}, nil
}

func (p *Prometheus) count(ctx context.Context, names Names, selector string, window time.Duration, at time.Time) (float64, error) {
	requests, err := p.query(ctx, fmt.Sprintf(`sum(increase(%s{%s, %s!=""}[%s]))`, names.Requests, selector, names.StatusLabel, seconds(window)), at)
	if err != nil || requests == nil {
		return 0, err
	}
	return *requests, nil
}

func (p *Prometheus) measure(ctx context.Context, names Names, selector string, window time.Duration, at time.Time) (*verdict.Measurement, error) {
	errorPercent, err := p.errorPercent(ctx, names, selector, window, at)
	if err != nil || errorPercent == nil {
		return nil, err
	}
	time95, err := p.query(ctx, fmt.Sprintf(`histogram_quantile(0.95, sum by (le) (increase(%s{%s}[%s])))`, names.Duration, selector, seconds(window)), at)
	if err != nil || time95 == nil {
		return nil, err
	}
	return &verdict.Measurement{ErrorPercent: *errorPercent, Time95: time.Duration(*time95 * float64(time.Second))}, nil
}

func (p *Prometheus) errorPercent(ctx context.Context, names Names, selector string, window time.Duration, at time.Time) (*float64, error) {
	return p.query(ctx, fmt.Sprintf(
		`100 * (sum(increase(%[1]s{%[2]s, %[3]s=~"5.."}[%[4]s])) or vector(0)) / sum(increase(%[1]s{%[2]s, %[3]s!=""}[%[4]s]))`,
		names.Requests, selector, names.StatusLabel, seconds(window)), at)
}

func (p *Prometheus) query(ctx context.Context, expression string, at time.Time) (*float64, error) {
	form := url.Values{"query": {expression}}
	if !at.IsZero() {
		form.Set("time", strconv.FormatInt(at.Unix(), 10))
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, p.address+"/api/v1/query", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := p.client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, largestBody))
	if err != nil {
		return nil, err
	}

	var answer struct {
		Status string `json:"status"`
		Error  string `json:"error"`
		Data   struct {
			Result []struct {
				Value [2]any `json:"value"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &answer); err != nil {
		return nil, fmt.Errorf("prometheus answered %d with something that is not JSON", response.StatusCode)
	}
	if response.StatusCode != http.StatusOK || answer.Status != "success" {
		return nil, fmt.Errorf("prometheus answered %d: %s", response.StatusCode, answer.Error)
	}
	if len(answer.Data.Result) == 0 {
		return nil, nil
	}
	if len(answer.Data.Result) > 1 {
		return nil, fmt.Errorf("prometheus answered %d series instead of one", len(answer.Data.Result))
	}
	text, ok := answer.Data.Result[0].Value[1].(string)
	if !ok {
		return nil, errors.New("prometheus answered a value that is not a number")
	}
	value, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return nil, err
	}
	if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
		return nil, nil
	}
	return &value, nil
}

func (v Version) selector() string {
	return fmt.Sprintf("application=%q, version=%q, digest=%q", v.Application, v.Version, v.Digest)
}

func seconds(duration time.Duration) string {
	return fmt.Sprintf("%ds", int(duration.Seconds()))
}
