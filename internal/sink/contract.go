// Package sink is the sink contract (DESIGN.md section 28): the
// lifecycle events of an instance, the bounded queue that root writes
// under the instance lock, and the delivery to the sink plugins outside
// the lock.
package sink

import (
	"context"
	"encoding/json"
	"os/user"
	"strconv"
	"time"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/plugin"
)

// Type is the plugin type of a sink.
const Type = "sink"

// ContractVersion is the version of the sink contract.
const ContractVersion = 1

// The operations of a sink. check is optional: pullgate doctor --sinks
// runs it; it must change nothing. promotion is optional: the promotion
// rule asks it (DESIGN.md section 26); it reads only, and gets only a
// SHA, never the commit.
const (
	OpPublish   = "publish"
	OpCheck     = "check"
	OpPromotion = "promotion"
)

// The answers of publish.
const (
	Accepted = "accepted"
	Retry    = "retry"
	Rejected = "rejected"
)

// What a sink can record (describe's "can").
const (
	CanDeployment   = "deployment"
	CanCommitStatus = "commit_status"
	CanEvent        = "event"
	CanPromotion    = "promotion"
)

// DefaultUser is the user of the sinks that pullgate ships, unless the
// catalog says another.
const DefaultUser = "pullgate-sink"

// Owner is the ID prefix of the plugins that pullgate ships.
const Owner = "code6x.pullgate/"

// HTTP is the ID of sink-http.
const HTTP = config.HTTPSinkPlugin

// GitHub is the ID of sink-github. It must be config.LegacyGitHubPlugin.
const GitHub = Owner + "sink-github"

func init() {
	plugin.Register(Type, plugin.Contract{Version: ContractVersion, Ops: map[string]plugin.Op{
		OpPublish:   {},
		OpCheck:     {Optional: true},
		OpPromotion: {Optional: true},
	}})
	plugin.Builtins = append(plugin.Builtins, Builtin("sink-http"), Builtin("sink-github"))
}

// Builtin is the catalog entry of a sink that pullgate ships: the
// pullgate binary with the arguments "plugin NAME".
func Builtin(name string) plugin.Entry {
	return plugin.Entry{
		ID: Owner + name, Type: Type, Path: "/usr/local/bin/pullgate", Args: []string{"plugin", name},
		Version: plugin.SelfSHA, SHA256: plugin.SelfSHA, User: DefaultUser,
	}
}

// Legacy changes the catalog for an instance with an old [github] block
// (DESIGN.md section 22): its sink-github runs as the owner of the gate
// files (uid: root), as the old code did, because the token file of
// [github] is owned by root. Only the builtin entry changes; an entry of
// plugins.toml stays as written.
func Legacy(cat *plugin.Catalog, cfg *config.Instance, uid uint32) {
	name := "root"
	if uid != 0 {
		u, err := user.LookupId(strconv.FormatUint(uint64(uid), 10))
		if err != nil {
			return // the builtin user stays; its checks then fail closed
		}
		name = u.Username
	}
	for _, s := range cfg.Sinks {
		if !s.Legacy {
			continue
		}
		if p := cat.Find(s.Plugin); p != nil && p.Builtin {
			p.User, p.Users = name, nil
		}
	}
}

// PublishIn is the data of publish.
type PublishIn struct {
	Event Event `json:"event"`
	// RemoteID is what this sink answered before for the same
	// deployment (Data.Deployment), or "".
	RemoteID   string          `json:"remote_id,omitempty"`
	Settings   json.RawMessage `json:"settings"`
	SecretFile string          `json:"secret_file,omitempty"`
}

// PublishOut is the answer of publish.
type PublishOut struct {
	Result string `json:"result"` // accepted, retry or rejected
	// RemoteID is an opaque ID the sink needs later for the same
	// deployment (a GitHub deployment id). It is kept also with retry.
	RemoteID string `json:"remote_id,omitempty"`
	Reason   string `json:"reason,omitempty"`
	// Alert is a fixed text for the owner, such as "the token is
	// refused". pullgate run sends it as a notice, at most once a day.
	Alert string `json:"alert,omitempty"`
}

// PromotionIn is the data of promotion: has SHA had success in the
// environment From, and nothing failed there since; by root's clock Now.
type PromotionIn struct {
	Settings   json.RawMessage `json:"settings"`
	SecretFile string          `json:"secret_file,omitempty"`
	From       string          `json:"from"`
	SHA        string          `json:"sha"`
	Now        time.Time       `json:"now"`
}

// The verdicts of promotion. Anything else, and every failure of the
// call, is a wait (fail closed).
const (
	PromoOK        = "ok"          // a success of SHA in From, and nothing failed since
	PromoNoSuccess = "no-success"  // no success of SHA in From yet
	PromoFailure   = "failure"     // a failure or an error in From after the success
	PromoWait      = "unreachable" // the answer is not known
)

// PromoFuture is how far after root's clock a success may be dated and
// still count (DESIGN.md section 26, rule 1): the clocks of two hosts
// differ a little.
const PromoFuture = 5 * time.Minute

// PromotionOut is the answer of promotion.
type PromotionOut struct {
	Verdict string `json:"verdict"`
	// Since is the first success of SHA in From (ok, failure).
	Since time.Time `json:"since,omitzero"`
	// Failure is the newest failure or error after Since (failure).
	Failure time.Time `json:"failure,omitzero"`
	Reason  string    `json:"reason,omitempty"`
	// Alert is a fixed text for the owner, such as "the token is
	// refused". pullgate run sends it as a notice, at most once a day.
	Alert string `json:"alert,omitempty"`
}

// Promoter is a sink that answers promotion; sink-github is one.
type Promoter interface {
	Promotion(ctx context.Context, in PromotionIn) PromotionOut
}

// CheckIn is the data of check.
type CheckIn struct {
	Settings   json.RawMessage `json:"settings"`
	SecretFile string          `json:"secret_file,omitempty"`
}

// CheckOut is the answer of check.
type CheckOut struct {
	OK     bool   `json:"ok"`
	Reason string `json:"reason,omitempty"`
}
