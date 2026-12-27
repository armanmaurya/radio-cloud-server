package library

import (
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	maxStationSize = 16 << 10
	maxPosition    = 100
)

// Station holds the details of a station.
type Station struct {
	Name          string   `json:"name"`
	Stream        Stream   `json:"stream"`
	Homepage      string   `json:"homepage"`
	Favicon       string   `json:"favicon"`
	Tags          []string `json:"tags"`
	LanguageCodes []string `json:"language_codes"`
	Region        Region   `json:"region"`

	// These are set when a station is added and cannot be edited.
	GeoLat   *float64 `json:"geo_lat"`
	GeoLong  *float64 `json:"geo_long"`
	IsCustom bool     `json:"is_custom"`
}

// Stream is one detail, because the rest only describes the URL.
type Stream struct {
	URL         string `json:"url"`
	URLResolved string `json:"url_resolved"`
	Codec       string `json:"codec"`
	Bitrate     int32  `json:"bitrate"`
}

// Region is one detail, because a subdivision belongs to its country.
type Region struct {
	CountryCode string `json:"country_code"`
	Subdivision string `json:"subdivision"`
}

// field is a detail that can be edited, and so can conflict.
type field struct {
	decode func(json.RawMessage) (any, error)
	get    func(*Station) any
	set    func(*Station, any)
	equal  func(a, b any) bool
}

func newField[T any](at func(*Station) *T, equal func(a, b T) bool) field {
	return field{
		decode: func(raw json.RawMessage) (any, error) {
			var v T
			if raw == nil {
				return nil, errors.New("missing value")
			}
			err := json.Unmarshal(raw, &v)
			if list, ok := any(v).([]string); ok {
				return orEmpty(list), err
			}
			return v, err
		},
		get:   func(s *Station) any { return *at(s) },
		set:   func(s *Station, v any) { *at(s) = v.(T) },
		equal: func(a, b any) bool { return equal(a.(T), b.(T)) },
	}
}

func same[T comparable](a, b T) bool { return a == b }

var fields = map[string]field{
	"name":           newField(func(s *Station) *string { return &s.Name }, same),
	"stream":         newField(func(s *Station) *Stream { return &s.Stream }, same),
	"homepage":       newField(func(s *Station) *string { return &s.Homepage }, same),
	"favicon":        newField(func(s *Station) *string { return &s.Favicon }, same),
	"tags":           newField(func(s *Station) *[]string { return &s.Tags }, slices.Equal),
	"language_codes": newField(func(s *Station) *[]string { return &s.LanguageCodes }, slices.Equal),
	"region":         newField(func(s *Station) *Region { return &s.Region }, same),
}

func (s *Station) texts() []string {
	return slices.Concat(s.Tags, s.LanguageCodes, []string{s.Name, s.Stream.URL, s.Stream.URLResolved,
		s.Stream.Codec, s.Homepage, s.Favicon, s.Region.CountryCode, s.Region.Subdivision})
}

func (s *Station) size() (size int) {
	for _, text := range s.texts() {
		size += len(text) + 1 // the 1 also bounds the number of empty tags
	}
	return size
}

// valid reports whether a station can be stored.
func (s *Station) valid() bool {
	hasZero := func(text string) bool { return strings.ContainsRune(text, 0) } // Postgres cannot store it
	return s.size() <= maxStationSize && !slices.ContainsFunc(s.texts(), hasZero) && s.Stream.Bitrate >= 0 &&
		strings.TrimSpace(s.Name) != "" && strings.TrimSpace(s.Stream.URL) != ""
}

// The app sends 1970 for stations it has no date for.
var earliestDate, latestDate = time.Unix(0, 0), time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)

// validDate keeps out dates that Postgres can store but JSON cannot hold.
// One of those would break every later answer to the account.
func validDate(t time.Time) bool {
	return !t.Before(earliestDate) && t.Before(latestDate)
}

// Not ending in 0 guarantees there is always room for a position before it.
var positionPattern = regexp.MustCompile(`^[0-9A-Za-z]*[1-9A-Za-z]$`)

func validPosition(p string) bool {
	return len(p) <= maxPosition && positionPattern.MatchString(p)
}
