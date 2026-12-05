// Package sink is the sink contract (DESIGN.md section 28): the
// lifecycle events of an instance, the bounded queue that root writes
// under the instance lock, and the delivery to the sink plugins outside
// the lock.
package sink

import (
	"encoding/json"
	"os/user"
	"strconv"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/plugin"
)

// Type is the plugin type of a sink.
const Type = "sink"

// ContractVersion is the version of the sink contract.
const ContractVersion = 1

// The operations of a sink. check is optional: pullgate doctor --sinks
// runs it; it must change nothing.
const (
	OpPublish = "publish"
	OpCheck   = "check"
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
)

// DefaultUser is the user of the sinks that pullgate ships, unless the
// catalog says another.
const DefaultUser = "pullgate-sink"

// Owner is the ID prefix of the plugins that pullgate ships.
const Owner = "code6x.pullgate/"

// HTTP is the ID of sink-http.
const HTTP = Owner + "sink-http"

// GitHub is the ID of sink-github. It must be config.LegacyGitHubPlugin.
const GitHub = Owner + "sink-github"

func init() {
	plugin.Register(Type, plugin.Contract{Version: ContractVersion, Ops: map[string]plugin.Op{
		OpPublish: {},
		OpCheck:   {Optional: true},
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
