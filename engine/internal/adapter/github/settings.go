package github

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jgchn/jingles/engine/internal/core"
)

// Mode is a posting mode: in manual, every write on a PR but a review is
// refused, reviews stay my pending review, and end actions and hold.ack wait
// for me.
type Mode string

const (
	ModeManual Mode = "manual"
	ModeAuto   Mode = "auto"
)

// Posting picks the mode per PR by its author: AutoAuthors' PRs are auto, the
// rest Default.
type Posting struct {
	Default     Mode     `json:"default"`
	AutoAuthors []string `json:"auto_authors"`
}

// Review is how a connection's PRs are reviewed.
type Review struct {
	IncludeTeamRequests bool `json:"include_team_requests"`
	// IgnoreChecks hold back neither a review nor an approval (an optional
	// coverage bot, say).
	IgnoreChecks []string `json:"ignore_checks"`
	// Approve lets a READY review of someone else's PR approve it (scope when-green).
	Approve bool `json:"approve"`
}

// FileSettings are what config.yaml says of a GitHub connection: its repos and
// its settings: block, keyed as there.
type FileSettings struct {
	Repos   []string `json:"repos"`
	Posting Posting  `json:"posting"`
	Review  Review   `json:"review"`
}

// Settings are a GitHub connection's settings as adapter.Connection.Settings
// carries them: FileSettings with what the controller adds.
type Settings struct {
	FileSettings
	Owner string `json:"owner"` // my login: whose PRs are mine
	// APIURL is GitHub's API root; default api.github.com. Tests point it at a
	// fake.
	APIURL string `json:"api_url"`
}

// Mine reports whether login is the owner's (GitHub logins ignore case).
func (s Settings) Mine(login string) bool { return strings.EqualFold(login, s.Owner) }

// Mode is the posting mode of a subject by author.
func (s FileSettings) Mode(author string) Mode {
	if slices.ContainsFunc(s.Posting.AutoAuthors, func(a string) bool { return strings.EqualFold(a, author) }) {
		return ModeAuto
	}
	return s.Posting.Default
}

// CheckSettings is the adapter's Info.Settings: it reads a connection's repos and
// settings strictly, checks them, and returns them with defaults filled in.
func CheckSettings(m map[string]any) (map[string]any, error) {
	f := FileSettings{Posting: Posting{Default: ModeManual}, Review: Review{IncludeTeamRequests: true}}
	if err := decode(m, &f, true); err != nil {
		return nil, err
	}
	var errs []error
	if len(f.Repos) == 0 {
		errs = append(errs, errors.New("repos: list at least one owner/name"))
	}
	for i, r := range f.Repos {
		if !core.ValidRepo(r) {
			errs = append(errs, fmt.Errorf("repos[%d]: want owner/name, got %q", i, r))
		} else if slices.Index(f.Repos, r) != i {
			errs = append(errs, fmt.Errorf("repos[%d]: %s listed twice", i, r))
		}
	}
	if m := f.Posting.Default; m != ModeManual && m != ModeAuto {
		errs = append(errs, fmt.Errorf("settings.posting.default: must be manual or auto, got %q", m))
	}
	for i, a := range f.Posting.AutoAuthors {
		if a == "" {
			errs = append(errs, fmt.Errorf("settings.posting.auto_authors[%d]: empty login", i))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	// CEL's config sees an unset list as empty, not null.
	if f.Posting.AutoAuthors == nil {
		f.Posting.AutoAuthors = []string{}
	}
	if f.Review.IgnoreChecks == nil {
		f.Review.IgnoreChecks = []string{}
	}
	var out map[string]any
	return out, decode(f, &out, false)
}

// DecodeFileSettings reads the settings CheckSettings returned.
func DecodeFileSettings(m map[string]any) (FileSettings, error) {
	var f FileSettings
	return f, decode(m, &f, false)
}

// DecodeSettings reads a connection's settings into Settings.
func DecodeSettings(m map[string]any) (Settings, error) {
	var s Settings
	if err := decode(m, &s, false); err != nil {
		return s, err
	}
	if s.Owner == "" {
		return s, errors.New("github settings: owner is required")
	}
	return s, nil
}

// decode converts v into out through JSON, refusing unknown keys when strict.
func decode(v, out any, strict bool) error {
	b, err := json.Marshal(v)
	if err == nil {
		d := json.NewDecoder(bytes.NewReader(b))
		if strict {
			d.DisallowUnknownFields()
		}
		err = d.Decode(out)
	}
	if err != nil {
		return fmt.Errorf("github settings: %w", err)
	}
	return nil
}
