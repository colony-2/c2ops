package codex

import (
	"bytes"
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

type providerFailure struct {
	code    string
	retry   bool
	status  int
	minimum time.Time
}

var (
	providerHTTPError = regexp.MustCompile(`(?i)^(?:unexpected status|http (?:status|error))[: ]+([1-5][0-9]{2})(?:[ :,(]|$)`)
	rateLimitNotice   = regexp.MustCompile(`^(?:(?:unexpected status|http (?:status|error))[: ]+429(?: +too many requests)?[ :,(]+)?rate limit (?:reached|exceeded)(?:[ .,:;()]|$)`)
	reconnectNotice   = regexp.MustCompile(`(?i)^reconnecting\.\.\. [0-9]+/[0-9]+(?: \((.*)\))?$`)
	networkNotice     = regexp.MustCompile(`(?i)^reconnecting\.\.\. waiting for network \((.*)\)$`)
)

type providerErrorDetail struct {
	Message    string          `json:"message"`
	Code       string          `json:"code"`
	Status     int             `json:"status"`
	StatusCode int             `json:"status_code"`
	RetryAfter json.RawMessage `json:"retry_after"`
	NotBefore  json.RawMessage `json:"not_before"`
}

func classifyProviderEvent(raw []byte, now time.Time) (providerFailure, bool) {
	var event struct {
		Type  string          `json:"type"`
		Error json.RawMessage `json:"error"`
		providerErrorDetail
	}
	if json.Unmarshal(raw, &event) != nil || (event.Type != "error" && event.Type != "turn.failed") {
		return providerFailure{}, false
	}
	detail := event.providerErrorDetail
	if len(event.Error) > 0 && json.Unmarshal(event.Error, &detail) != nil {
		return providerFailure{}, false
	}
	text := strings.ToLower(strings.TrimSpace(detail.Message))
	reconnecting := reconnectNotice.FindStringSubmatch(text)
	if reconnecting == nil {
		reconnecting = networkNotice.FindStringSubmatch(text)
	}
	if reconnecting != nil {
		text = reconnecting[1]
	}
	status := detail.Status
	if status == 0 {
		status = detail.StatusCode
	}
	if status == 0 {
		if match := providerHTTPError.FindStringSubmatch(text); match != nil {
			status, _ = strconv.Atoi(match[1])
		}
	}
	code := strings.ToLower(detail.Code)
	var notBefore time.Time
	if len(detail.NotBefore) > 0 && json.Unmarshal(detail.NotBefore, &notBefore) != nil {
		notBefore = time.Time{}
	}
	result := providerFailure{status: status, minimum: notBefore}
	if floor := providerRetryFloor(detail.RetryAfter, now); floor.After(result.minimum) {
		result.minimum = floor
	}
	switch {
	case code == "insufficient_quota" || code == "billing_hard_limit_reached" || code == "usage_limit_reached" || status == 402 ||
		strings.Contains(text, "insufficient_quota") || strings.Contains(text, "billing_hard_limit_reached") ||
		strings.Contains(text, "usage_limit_reached") || strings.HasPrefix(text, "you exceeded your current quota"):
		result.code = "provider_quota"
	case code == "invalid_api_key" || code == "authentication_error" || status == 401 || status == 403 || strings.HasPrefix(text, "missing api key"):
		result.code = "provider_auth"
	case code == "model_not_found" || code == "invalid_request_error" || status == 400 || status == 404 || status == 422:
		result.code = "provider_request"
	case code == "model_at_capacity" || code == "model_capacity" || strings.HasPrefix(text, "selected model is at capacity."):
		result.code, result.retry = "provider_capacity", true
	case code == "rate_limit_exceeded" || (status == http.StatusTooManyRequests && rateLimitNotice.MatchString(text)):
		result.code, result.retry = "provider_rate_limit", true
	case status == http.StatusTooManyRequests:
		return result, false
	case code == "service_unavailable" || code == "overloaded_error" || status == 502 || status == 503 || status == 504:
		result.code, result.retry = "provider_unavailable", true
	case code == "connection_error" || code == "stream_disconnected" || strings.HasPrefix(text, "stream disconnected before completion:") ||
		strings.HasPrefix(text, "cannot connect to api endpoint") || strings.HasPrefix(text, "error sending request for url") ||
		strings.HasPrefix(text, "connection failed: error sending request") || strings.HasPrefix(text, "connection refused") || strings.HasPrefix(text, "connection reset by peer"):
		result.code, result.retry = "provider_transport", true
	}
	return result, reconnecting != nil && (result.retry || (text == "" && event.Type == "error"))
}

func providerRetryFloor(value json.RawMessage, now time.Time) time.Time {
	var text string
	if json.Unmarshal(value, &text) != nil {
		text = string(value)
	}
	if seconds, err := strconv.ParseUint(text, 10, 32); err == nil {
		return now.Add(time.Duration(seconds) * time.Second)
	}
	if date, err := http.ParseTime(text); err == nil {
		return date
	}
	return time.Time{}
}

const (
	providerReconnectTimeout = 2 * time.Minute
	providerStartupTimeout   = 5 * time.Minute
	maxObserverLine          = 8 * 1024 * 1024
)

type providerObserver struct {
	mu               sync.Mutex
	line             []byte
	dropping         bool
	uncertain        bool
	started          bool
	reconnect        time.Time
	failure          providerFailure
	completed        bool
	terminal         bool
	changed          chan struct{}
	reconnectTimeout time.Duration
	startupTimeout   time.Duration
}

func newProviderObserver() *providerObserver {
	return &providerObserver{changed: make(chan struct{}, 1), reconnectTimeout: providerReconnectTimeout, startupTimeout: providerStartupTimeout}
}

func (obs *providerObserver) write(data []byte) {
	obs.mu.Lock()
	defer obs.mu.Unlock()
	for len(data) > 0 {
		part, tail, complete := bytes.Cut(data, []byte{'\n'})
		if !obs.dropping && len(obs.line)+len(part) <= maxObserverLine {
			obs.line = append(obs.line, part...)
		} else {
			obs.dropping, obs.uncertain = true, true
		}
		if complete {
			if !obs.dropping {
				obs.observe(obs.line, time.Now())
			}
			obs.line, obs.dropping = obs.line[:0], false
		}
		data = tail
	}
	select {
	case obs.changed <- struct{}{}:
	default:
	}
}

func (obs *providerObserver) observe(raw []byte, now time.Time) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return
	}
	var event codexEvent
	if json.Unmarshal(raw, &event) != nil || event.Type == "" {
		obs.uncertain = true
		return
	}
	switch event.Type {
	case "turn.started":
		obs.completed, obs.terminal = false, false
	case "turn.completed":
		obs.started, obs.completed, obs.terminal = true, true, true
		obs.reconnect, obs.failure = time.Time{}, providerFailure{}
	case "error", "turn.failed":
		failure, reconnect := classifyProviderEvent(raw, now)
		if event.Type == "turn.failed" {
			obs.terminal, obs.completed = true, false
		}
		if failure.code != "" || !reconnect {
			if failure.retry && obs.failure.retry && obs.failure.minimum.After(failure.minimum) {
				failure.minimum = obs.failure.minimum
			}
			obs.failure = failure
		}
		if reconnect && !obs.terminal {
			if obs.reconnect.IsZero() {
				obs.reconnect = now
			}
		} else if !failure.retry {
			obs.reconnect = time.Time{}
		}
	case "item.started", "item.updated", "item.completed":
		var item eventItem
		if json.Unmarshal(event.Item, &item) != nil || item.ID == "" {
			obs.uncertain = true
			return
		}
		switch item.kind() {
		case "":
			obs.uncertain = true
		case "error":
		default:
			obs.started = true
			obs.reconnect, obs.failure = time.Time{}, providerFailure{}
		}
	case "thread.started", "session.created":
	default:
		obs.uncertain = true
	}
}

func (obs *providerObserver) deadline(start time.Time) (time.Time, string) {
	obs.mu.Lock()
	defer obs.mu.Unlock()
	if !obs.reconnect.IsZero() && !obs.terminal {
		deadline := obs.reconnect.Add(obs.reconnectTimeout)
		if !obs.started && start.Add(obs.startupTimeout).Before(deadline) {
			deadline = start.Add(obs.startupTimeout)
		}
		return deadline, "provider_transport"
	}
	if !obs.started && !obs.terminal {
		return start.Add(obs.startupTimeout), "codex_startup_timeout"
	}
	return time.Time{}, ""
}

func (obs *providerObserver) finish() (providerFailure, bool) {
	obs.mu.Lock()
	defer obs.mu.Unlock()
	obs.observe(obs.line, time.Now())
	return obs.failure, obs.uncertain
}
