package config

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// Hours is a part of every day, in minutes from midnight. From can be after To, for one that goes past midnight,
// and the two are the same only when there is none.
type Hours struct{ From, To int }

var errHours = errors.New(`use the form "22:00-07:00"`)

// ParseHours reads hours such as "22:00-07:00". "" is none.
func ParseHours(s string) (Hours, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return Hours{}, nil
	}
	from, to, ok := strings.Cut(s, "-")
	if !ok {
		return Hours{}, errHours
	}
	h := Hours{}
	for at, text := range map[*int]string{&h.From: from, &h.To: to} {
		t, err := time.Parse("15:04", strings.TrimSpace(text))
		if err != nil {
			return Hours{}, errHours
		}
		*at = t.Hour()*60 + t.Minute()
	}
	if !h.Any() {
		return Hours{}, errors.New("they begin and end at the same time")
	}
	return h, nil
}

// Any reports whether there are any.
func (h Hours) Any() bool { return h.From != h.To }

// Has reports whether t is in them, by its own clock.
func (h Hours) Has(t time.Time) bool {
	m := t.Hour()*60 + t.Minute()
	if h.From > h.To {
		return m >= h.From || m < h.To
	}
	return m >= h.From && m < h.To
}

func (h Hours) String() string {
	if !h.Any() {
		return ""
	}
	return fmt.Sprintf("%02d:%02d-%02d:%02d", h.From/60, h.From%60, h.To/60, h.To%60)
}
