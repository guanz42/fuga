package serve

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"fuga/internal/config"
	"fuga/internal/engine"
	"fuga/internal/provider"
	"fuga/internal/state"
)

const discussionStateLimit = 12 << 20

type DiscussionOwner struct{ Channel, Platform, App, Tenant, User, Chat string }

type discussionSnapshot struct {
	DesignQA     *Discussion `json:",omitempty"`
	Version      int
	Owner        DiscussionOwner
	Active       string
	Design       *DesignChat `json:",omitempty"`
	Activated    time.Time
	Seen         map[string]time.Time
	Drafts       map[string]*Discussion
	EntryMessage string
	EntryAt      time.Time
	LastHint     time.Time
	Quick        bool
}

type Discussion struct {
	ID, Alias, Phase string
	Revision         int
	Updated          time.Time
	Baseline         DiscussionBaseline
	Current          *DiscussionVersion
	Versions         []DiscussionVersion
	Analysis         *engine.RequirementAnalysis
	Inputs           []string
	Replies          map[int]string `json:",omitempty"` // Analysis recap keyed by the last input it addressed.
	InspectID        string         `json:",omitempty"`
	Processed        int
	Calls            int
	Attempt          string
	Boot             string
	PGID             int
	Identity         provider.ModelIdentity
	AnalysisProvider config.DiscussionProviderConfig
	Usage            provider.Usage
	Status           string
	BasisDirty       bool
	BasisChanged     bool
	ManualMode       bool
	NeedsAnalysis    bool
	Deliver          bool
	SendAt           time.Time
	SendAttempts     int
	CardID           string
	PatchID          string `json:",omitempty"`
	ReplyID          string // A text reply can be quoted, but never authorizes a card action.
	Panel            string // Pending delivery, empty for the default card.
	AnalysisFailed   bool
	SourceTask       string
	ConfirmDigest    string
	ConfirmCard      string
	ConfirmRev       int
	TaskID           string
	Launch           string
}

type DiscussionBaseline struct {
	Ref, SHA, RepoHash, ConfigHash, Command, Targets, Mode string
	Pinned                                                 bool
}
type DiscussionVersion struct {
	Number   int
	Draft    engine.RequirementDraft
	Baseline DiscussionBaseline
}

func (v DiscussionVersion) Digest() string {
	raw, _ := json.Marshal(v)
	return state.SHA256String(string(raw))
}

func discussionKey(o DiscussionOwner) string {
	raw, _ := json.Marshal(o)
	return state.SHA256String(string(raw))
}

func newDiscussionID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}

func privateDiscussionDir(dir string) error {
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm() != 0o700 {
		return errors.New("unsafe discussion directory")
	}
	return nil
}

func readDiscussion(dir string) (discussionSnapshot, error) {
	var s discussionSnapshot
	f, err := os.OpenFile(filepath.Join(dir, "state.json"), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return s, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 ||
		info.Size() > discussionStateLimit {
		return s, errors.New("unsafe discussion snapshot")
	}
	raw, err := io.ReadAll(io.LimitReader(f, discussionStateLimit+1))
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		return s, errors.New("invalid discussion snapshot")
	}
	if s.Version != 1 || discussionKey(s.Owner) != filepath.Base(dir) || s.Seen == nil || s.Drafts == nil {
		return s, errors.New("invalid discussion snapshot owner or schema")
	}
	for id, d := range s.Drafts {
		if d == nil || !validDiscussionID(id) || id != d.ID {
			return s, errors.New("invalid stored discussion ID")
		}
	}
	return s, nil
}

func validDiscussionID(id string) bool {
	_, err := hex.DecodeString(id)
	return len(id) == 32 && err == nil
}

func writeDiscussion(dir string, s discussionSnapshot) error {
	body, err := json.Marshal(s)
	if err != nil {
		return err
	}
	if len(body) > discussionStateLimit {
		return errors.New("discussion storage limit reached")
	}
	f, err := os.CreateTemp(dir, ".state-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if _, err := f.Write(body); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), filepath.Join(dir, "state.json")); err != nil {
		return err
	}
	return syncDiscussionDir(dir)
}

func syncDiscussionDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := f.Sync(); err != nil {
		return fmt.Errorf("sync discussion directory: %w", err)
	}
	return nil
}
