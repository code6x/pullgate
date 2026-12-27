package hostconfig

import (
	"slices"
	"strings"

	"github.com/code6x/pullgate/internal/hostfolder"
	"github.com/code6x/pullgate/internal/plugin"
)

// who says who may change a key of the config, the strictest first.
type who int

const (
	onlyRoot who = iota // root by hand: a commit that changes it is refused
	pairing             // a tap, and a pairing of this account for this commit
	rule                // a tap, when a rule of Decide does not refuse it
	tap                 // a tap on the line that shows it
)

// decision is who may change a key, and for onlyRoot why. fix is "" for
// byHand.
type decision struct {
	who      who
	why, fix string
}

// instanceFile stands for NAME.toml in fields.
const instanceFile = "NAME.toml"

var (
	oldKey      = decision{onlyRoot, "It is a key of an older version, or a path that the units set", ""}
	channelKeys = decision{onlyRoot, "It carries the answers of the approvers, so no commit changes more than chat_id", ""}
	updates     = decision{onlyRoot, "It says how pullgate itself is updated and checked", ""}
	passkeys    = decision{onlyRoot, "A passkey signs what a chat cannot", "Fix: use pullgate approver add or remove on the host, then copy its " + hostfolder.ListenerFile}
	reboots     = decision{onlyRoot, "It is the command and the notice of /reboot", ""}
	adds        = decision{onlyRoot, "It says which recipes a message in the chat may add", ""}
	configBlock = decision{onlyRoot, "A host has one config instance, and root makes it", "Fix: remove the block"}
)

// fields has a decision for every key of the files (DESIGN.md section 38). A
// key that is not here is refused, so a new key needs a decision:
// TestEveryKeyHasADecision fails without one. The key of a table array has no
// element, and a key with a free table as its value (settings, users) stands
// for all keys below it.
var fields = map[string]map[string]decision{
	hostfolder.ListenerFile: {
		"instances":      {who: rule}, // instances
		"approval_level": {who: rule}, // levels

		"approver.name":    {who: pairing}, // people
		"approver.channel": {who: pairing},
		"approver.id":      {who: pairing},
		"approver.reboot":  {who: pairing},
		"approver.update":  {who: tap},

		"channel.name":             channelKeys,
		"channel.plugin":           channelKeys,
		"channel.secret_file":      channelKeys,
		"channel.user":             channelKeys,
		"channel.settings":         channelKeys,
		"channel.settings.chat_id": {who: pairing}, // chats

		"host_check.command":                 {who: rule}, // hostCheck
		"host_check.interval":                {who: rule},
		"host_check.notices_per_day":         {who: rule},
		"host_check.heartbeat_url_file":      {who: rule},
		"host_check.heartbeat_fail_url_file": {who: rule},
		"host_check.timeout":                 {who: tap},

		"updates.check":         updates,
		"updates.listener_user": updates,
		"updates.gh":            updates,
		"updates.test_server":   updates,

		"signing.rp_id":                  passkeys,
		"signing.origin":                 passkeys,
		"signing.page":                   passkeys,
		"signing.refuse_synced_passkeys": passkeys,
		"passkey.approver":               passkeys,
		"passkey.channel":                passkeys,
		"passkey.credential_id":          passkeys,
		"passkey.alg":                    passkeys,
		"passkey.public_key":             passkeys,

		"reboot.command": reboots,
		"reboot.notice":  reboots,

		"add.telegram":                       adds,
		"add.telegram_allow.repo":            adds,
		"add.telegram_allow.signer_workflow": adds,
		"add.test_server":                    adds,

		"token_file": oldKey,
		"owner_id":   oldKey,
		"chat_id":    oldKey,
		"api_url":    oldKey,
		"spool_dir":  oldKey,
		"state_file": oldKey,
	},
	// channels: not the plugin of a channel, and not one that pullgate ships.
	// secretUsers: not one that gets a secret, or has the user of one.
	// autoPlugins: not one that an instance in auto mode names, and no release
	// source or verifier while there is such an instance.
	plugin.File: {
		"plugin.id":           {who: rule},
		"plugin.type":         {who: rule},
		"plugin.path":         {who: rule},
		"plugin.args":         {who: rule},
		"plugin.version":      {who: rule},
		"plugin.sha256":       {who: rule},
		"plugin.timeout":      {who: rule},
		"plugin.output_limit": {who: rule},
		"plugin.user":         {who: rule},
		"plugin.users":        {who: rule},
		"plugin.env":          {who: rule},
	},
	// In auto mode a tap is not enough for any of these with a GATE mark.
	instanceFile: {
		"mode":           {who: rule}, // eachInstance
		"approval_level": {who: rule}, // levels
		"on_failure":     {who: tap},
		"host":           {who: tap},
		"approvers":      {who: tap},

		"repo.url":         {who: tap},
		"repo.branch":      {who: tap},
		"repo.dir":         {who: tap},
		"repo.deploy_key":  {who: tap},
		"repo.known_hosts": {who: rule}, // the folder check: always the same path

		"commands.check":            {who: tap},
		"commands.summary":          {who: tap},
		"commands.apply":            {who: tap},
		"commands.health":           {who: tap},
		"commands.summary_required": {who: tap},
		"commands.check_user":       {who: rule}, // eachInstance
		"commands.check_timeout":    {who: tap},
		"commands.apply_timeout":    {who: tap},
		"commands.check_sandbox":    {who: tap},
		"commands.check_network":    {who: tap},
		"commands.check_memory":     {who: tap},
		"commands.check_tasks":      {who: tap},
		"commands.drift":            {who: rule}, // eachInstance: not new, not removed
		"commands.drift_timeout":    {who: tap},
		"commands.reboot":           {who: rule}, // eachInstance: not new, not removed
		"commands.boot_timeout":     {who: tap},

		"watch.paths":                  {who: rule}, // eachInstance
		"limits.questions_per_day":     {who: tap},
		"limits.approval_ttl":          {who: tap},
		"limits.max_failed_tries":      {who: tap},
		"limits.max_files":             {who: tap},
		"limits.max_tree_bytes":        {who: tap},
		"limits.allow_older":           {who: tap},
		"limits.refuse_symlinks":       {who: tap},
		"limits.settle":                {who: tap},
		"limits.reask_after":           {who: tap},
		"limits.drift_notices_per_day": {who: tap},
		"listener.user":                {who: rule}, // the folder check: the listener_user of [updates]
		"drift.reapply":                {who: tap},

		"promotion.from":    {who: tap},
		"promotion.sink":    {who: tap},
		"promotion.min_age": {who: tap},

		"sink.name":          {who: tap},
		"sink.plugin":        {who: rule}, // sinks
		"sink.secret_file":   {who: rule},
		"sink.settings":      {who: rule},
		"sink.summary":       {who: tap},
		"github.repository":  {who: rule}, // sinks: the old form of a [[sink]]
		"github.environment": {who: rule},
		"github.token_file":  {who: rule},
		"github.api_url":     {who: rule},

		"instances.gh":                    {who: tap},
		"instances.allow.repo":            {who: tap},
		"instances.allow.signer_workflow": {who: tap},
		"instances.allow.min_version":     {who: tap},
		"instances.allow.source":          {who: tap},
		"instances.allow.base":            {who: tap},
		"instances.test_server":           {who: rule}, // the folder check: never

		"config.allow_auto":           configBlock,
		"config.allow_empty_watch":    configBlock,
		"config.allow_host_check_off": configBlock,
	},
}

// decided is the decision for the key field of a file. A table (an empty one,
// or the order of a table array) has the strictest one of its keys.
func decided(file, field string) decision {
	t := fields[file]
	for k := field; ; {
		if x, ok := t[k]; ok {
			return x
		}
		i := strings.LastIndex(k, ".")
		if i < 0 {
			break
		}
		k = k[:i]
	}
	out := decision{who: tap + 1}
	for k, x := range t {
		if strings.HasPrefix(k, field+".") && (x.who < out.who || (x.who == out.who && x.why < out.why)) {
			out = x
		}
	}
	if out.who > tap {
		return decision{onlyRoot, "This pullgate has no rule for this key", ""}
	}
	return out
}

// keys refuses a change of each key that only root changes, once for each
// table.
func (d *decider) keys(changes []hostfolder.Change) {
	var seen []string
	for _, c := range changes {
		file := c.File
		if name, ok := strings.CutSuffix(file, ".toml"); ok && find(d.cur, name) != nil {
			file = instanceFile
		}
		if fields[file] == nil || c.Key == "" || c.File == d.v.Instance+".toml" {
			continue // the host keys, a comment, or the config instance (own)
		}
		field := c.Field()
		x := decided(file, field)
		top, _, _ := strings.Cut(field, ".")
		if x.who != onlyRoot || slices.Contains(seen, c.File+" "+top) {
			continue
		}
		seen = append(seen, c.File+" "+top)
		fix := x.fix
		if fix == "" {
			fix = byHand
		}
		d.refuse("%s: [%s] differs from the host (%s), and only root changes it. "+x.why+". "+fix, c.File, top, c.Key)
	}
}
