package sink

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"time"

	"github.com/code6x/pullgate/internal/state"
)

// The lifecycle events (DESIGN.md section 28). The CloudEvents type is
// "dev.pullgate." + the name.
const (
	QuestionSent    = "question_sent"    // a question for a commit went to the owner
	Approved        = "approved"         // the owner tapped Apply (or auto mode approved)
	Skipped         = "skipped"          // the owner tapped Skip
	ApplyStarted    = "apply_started"    // the apply command starts
	Applied         = "applied"          // apply and health passed
	Failed          = "failed"           // apply or health failed; Outcome says what follows
	RollbackStarted = "rollback_started" // the rollback to the old commit starts
	RolledBack      = "rolled_back"      // the rollback passed: the old commit is live again
	Broken          = "broken"           // a rollback or a fix forward failed
	CutOff          = "cut_off"          // an apply in progress was cut off (a crash or a stop)
	Paused          = "paused"
	Resumed         = "resumed"
)

// Names are all events, in the order of the docs.
var Names = []string{QuestionSent, Approved, Skipped, ApplyStarted, Applied, Failed, RollbackStarted, RolledBack, Broken, CutOff, Paused, Resumed}

// The outcomes of Failed and Broken.
const (
	OutcomeHeld          = "held"            // failed: held; the host may be in a half state
	OutcomeRollingBack   = "rolling_back"    // failed: the rollback starts
	OutcomeFixForward    = "fix_forward"     // applied: a fix forward ended the broken state; broken: it failed
	OutcomeRollbackFails = "rollback_failed" // broken: the rollback failed
	OutcomeStopped       = "stopped"         // cut_off
	OutcomeBroken        = "broken"          // failed: a fix forward failed; the instance stays broken
)

// The CDEvents names, where they fit.
const (
	CDServiceDeployed   = "dev.cdevents.service.deployed.0.2.0"
	CDServiceUpgraded   = "dev.cdevents.service.upgraded.0.2.0"
	CDServiceRolledBack = "dev.cdevents.service.rolledback.0.2.0"
)

// Event is one lifecycle event in the CloudEvents envelope (structured
// mode, JSON). Its id is the same across retries.
type Event struct {
	SpecVersion     string    `json:"specversion"` // "1.0"
	ID              string    `json:"id"`
	Source          string    `json:"source"` // "pullgate://HOST/INSTANCE"
	Type            string    `json:"type"`   // "dev.pullgate.applied"
	Time            time.Time `json:"time"`
	DataContentType string    `json:"datacontenttype"`
	Data            Data      `json:"data"`
}

// Data is the data of an event. It never holds output of a command, a
// secret or a path of the host. The names in Summary are text that the
// recipe wrote for every reader.
type Data struct {
	Event    string `json:"event"` // the name, such as "applied"
	Instance string `json:"instance"`
	Host     string `json:"host"`
	Repo     string `json:"repo"`
	SHA      string `json:"sha,omitempty"`
	OldSHA   string `json:"old_sha,omitempty"`
	// Deployment links the events of one apply or one rollback:
	// apply_started, applied or failed; rollback_started, rolled_back or
	// broken; cut_off.
	Deployment string `json:"deployment,omitempty"`
	Sequence   uint64 `json:"sequence"`
	Outcome    string `json:"outcome,omitempty"`
	// Approver is the name of the [[approver]] who decided, in approved,
	// skipped and apply_started: a label that the owner chose in
	// listener.toml, never an ID of a channel. Empty for mode = "auto".
	Approver string `json:"approver,omitempty"`
	// Summary is the summary that the recipe wrote and root checked, in
	// applied, failed and broken, only for a sink with summary = true.
	Summary *state.Summary `json:"summary,omitempty"`
	// CDEvent is the CDEvents type that fits, or "".
	CDEvent string `json:"cdevent,omitempty"`
}

// TypeOf is the CloudEvents type of an event name.
func TypeOf(name string) string { return "dev.pullgate." + name }

// Source is the CloudEvents source of an instance: pullgate://HOST/NAME.
// The host label is free text, but the host part of a URI is not: each
// byte that is not a letter, a digit, '.', '_', '~' or '-' becomes '-',
// so a space, a slash, a colon or an '@' cannot change the parts of the
// URI, and every URI parser reads it. The exact label is in data.host.
// NAME is a valid instance name already.
func Source(host, name string) string {
	b := []byte(host)
	for i, c := range b {
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '.' || c == '_' || c == '~'
		if !ok {
			b[i] = '-'
		}
	}
	return "pullgate://" + string(b) + "/" + name
}

// Check reports whether e has the fields that every event has. A sink
// plugin checks it before it sends anything: an empty or partial event
// is a bad request, never a post.
func (e *Event) Check() error {
	switch {
	case e.SpecVersion != "1.0":
		return errors.New("specversion is not 1.0")
	case e.ID == "" || e.Source == "" || e.Time.IsZero():
		return errors.New("id, source or time is empty")
	case e.Data.Event == "" || e.Type != TypeOf(e.Data.Event):
		return errors.New("type and data.event do not match")
	case e.Data.Instance == "":
		return errors.New("data.instance is empty")
	}
	return nil
}

// NewID is a random id: 128 bits, hex.
func NewID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
