package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// When the gateway's spend record is not used, the session is priced here: the
// transcript's tokens at the rates the gateway publishes on /model/info. Calls
// Claude Code makes without writing them to the transcript are not seen, so the
// result reads low.

// modelPrices maps a gateway model name to its model_info.
type modelPrices map[string]map[string]any

// usageRecord is what pricing needs to know about one reply.
type usageRecord struct {
	model                                 string
	at                                    time.Time
	input, output, read, write5m, write1h int64
	copied                                bool // carried over from another session, billed there
}

const (
	priceMaxAge  = time.Hour
	priceBackoff = 10 * time.Minute

	rateInput   = "input_cost_per_token"
	rateOutput  = "output_cost_per_token"
	rateRead    = "cache_read_input_token_cost"
	rateWrite   = "cache_creation_input_token_cost"
	rateWrite1h = "cache_creation_input_token_cost_above_1hr"
)

var tierKey = regexp.MustCompile(`^(.+)_above_([0-9]+)k_tokens$`)

// rate is the price per token of one kind for a request of this prompt size at
// this time: the off-peak rate inside its window, else the long-prompt tier the
// prompt falls in, else the flat rate.
func rate(info map[string]any, field string, prompt int64, at time.Time) (float64, bool) {
	if off, ok := info["off_peak_pricing"].(map[string]any); ok && inOffPeak(off, at) {
		if v, ok := off[field].(float64); ok {
			return v, true
		}
	}
	best, value := int64(0), 0.0
	for key, raw := range info {
		m := tierKey.FindStringSubmatch(key)
		if m == nil || m[1] != field {
			continue
		}
		v, ok := raw.(float64)
		n, err := strconv.ParseInt(m[2], 10, 64)
		if ok && err == nil && prompt > n*1000 && n > best {
			best, value = n, v
		}
	}
	if best > 0 {
		return value, true
	}
	v, ok := info[field].(float64)
	return v, ok
}

func inOffPeak(block map[string]any, at time.Time) bool {
	zone := time.UTC
	if name, ok := block["weekday_timezone"].(string); ok {
		if loc, err := time.LoadLocation(name); err == nil {
			zone = loc
		}
	}
	at = at.UTC()
	minute := at.Hour()*60 + at.Minute()
	if inHours(block["hours_utc"], minute) {
		return true
	}
	windows, _ := block["windows"].([]any)
	for _, w := range windows {
		if rule, ok := w.(map[string]any); ok && onWeekday(rule["weekdays"], at.In(zone).Weekday()) && inHours(rule["hours_utc"], minute) {
			return true
		}
	}
	return false
}

// inHours takes "HH:MM-HH:MM" or a list of them. A window may wrap past
// midnight; equal ends cover the whole day.
func inHours(spec any, minute int) bool {
	list, ok := spec.([]any)
	if !ok {
		list = []any{spec}
	}
	for _, item := range list {
		text, ok := item.(string)
		if !ok {
			continue
		}
		from, to, ok := strings.Cut(text, "-")
		a, errA := time.Parse("15:04", from)
		b, errB := time.Parse("15:04", to)
		if !ok || errA != nil || errB != nil {
			continue
		}
		start, end := a.Hour()*60+a.Minute(), b.Hour()*60+b.Minute()
		switch {
		case start == end:
			return true
		case start < end && minute >= start && minute < end:
			return true
		case start > end && (minute >= start || minute < end):
			return true
		}
	}
	return false
}

// onWeekday takes ISO numbers (1 = Monday) or English names; none means every day.
func onWeekday(spec any, day time.Weekday) bool {
	list, ok := spec.([]any)
	if !ok || len(list) == 0 {
		return true
	}
	iso := int(day)
	if iso == 0 {
		iso = 7
	}
	for _, item := range list {
		switch v := item.(type) {
		case float64:
			if int(v) == iso {
				return true
			}
		case string:
			if strings.EqualFold(v, day.String()) || strings.EqualFold(v, day.String()[:3]) {
				return true
			}
		}
	}
	return false
}

// costOf prices one reply. It reports false for a model without a price.
func costOf(prices modelPrices, r usageRecord) (float64, bool) {
	info, ok := prices[r.model]
	if !ok {
		return 0, false
	}
	prompt := r.input + r.read + r.write5m + r.write1h
	in, okIn := rate(info, rateInput, prompt, r.at)
	out, okOut := rate(info, rateOutput, prompt, r.at)
	if !okIn || !okOut {
		return 0, false
	}
	or := func(field string, fallback float64) float64 {
		if v, ok := rate(info, field, prompt, r.at); ok {
			return v
		}
		return fallback
	}
	read := or(rateRead, in)
	write := or(rateWrite, in)
	write1h := or(rateWrite1h, write)
	return float64(r.input)*in + float64(r.output)*out + float64(r.read)*read +
		float64(r.write5m)*write + float64(r.write1h)*write1h, true
}

// estimateCost prices a whole session, or nothing: a total that silently left
// out an unpriced model would look complete.
func estimateCost(prices modelPrices, records []usageRecord) (float64, bool) {
	if len(prices) == 0 || len(records) == 0 {
		return 0, false
	}
	var total float64
	for _, r := range records {
		usd, ok := costOf(prices, r)
		if !ok {
			return 0, false
		}
		total += usd
	}
	return total, true
}

func fetchModelPrices(client *http.Client, base, key string) (modelPrices, error) {
	u, err := url.Parse(base)
	if err != nil {
		return nil, err
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/model/info"
	gwCalls.wait(u.Host)
	ctx, cancel := context.WithTimeout(context.Background(), gwFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := client.Do(req)
	if err != nil {
		return nil, errors.New("request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, &gatewayError{Status: resp.StatusCode, Msg: http.StatusText(resp.StatusCode)}
	}
	var listing struct {
		Data []struct {
			Name string         `json:"model_name"`
			Info map[string]any `json:"model_info"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, gwMaxBody)).Decode(&listing); err != nil {
		return nil, &gatewayError{Msg: "bad model list"}
	}
	prices := modelPrices{}
	for _, m := range listing.Data {
		if _, seen := prices[m.Name]; !seen && m.Name != "" && m.Info != nil {
			prices[m.Name] = m.Info
		}
	}
	return prices, nil
}
