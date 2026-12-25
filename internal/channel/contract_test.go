package channel

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/config"
	"github.com/code6x/pullgate/internal/plugin"
)

func goodIn() ServeIn {
	return ServeIn{Channel: "telegram", Settings: json.RawMessage(`{"chat_id":1}`), SecretFile: "/run/credentials/x/bot-token",
		Approvers: []Approver{{Name: "owner", ID: "111", Update: true}}, Instances: []string{"config-repo"},
		SpoolDir: "/var/spool/pullgate", StateFile: "/var/lib/pullgate-listener/state.json"}
}

func TestReadServeIn(t *testing.T) {
	b, err := Request(OpServe, goodIn())
	if err != nil {
		t.Fatal(err)
	}
	in, err := ReadServeIn(bytes.NewReader(b))
	if err != nil || in.Channel != "telegram" || len(in.Approvers) != 1 {
		t.Fatalf("%+v %v", in, err)
	}
	bad := map[string]func(*ServeIn){
		"no channel":        func(i *ServeIn) { i.Channel = "" },
		"bad channel":       func(i *ServeIn) { i.Channel = "../x" },
		"no approver":       func(i *ServeIn) { i.Approvers = nil },
		"bad approver":      func(i *ServeIn) { i.Approvers[0].Name = "A B" },
		"empty approver id": func(i *ServeIn) { i.Approvers[0].ID = "" },
		"no instance":       func(i *ServeIn) { i.Instances = nil },
		"bad instance":      func(i *ServeIn) { i.Instances = []string{"../etc"} },
		"twice":             func(i *ServeIn) { i.Instances = []string{"config-repo", "config-repo"} },
		"relative spool":    func(i *ServeIn) { i.SpoolDir = "spool" },
		"unclean state":     func(i *ServeIn) { i.StateFile = "/var/lib/../x" },
		"relative secret":   func(i *ServeIn) { i.SecretFile = "bot-token" },
		"no state":          func(i *ServeIn) { i.StateFile = "" },
	}
	for name, f := range bad {
		in := goodIn()
		in.Approvers = append([]Approver(nil), in.Approvers...)
		f(&in)
		b, _ := Request(OpServe, in)
		if _, err := ReadServeIn(bytes.NewReader(b)); err == nil {
			t.Errorf("%s: taken", name)
		}
	}
	for name, raw := range map[string]string{
		"another contract": `{"contract":"sink","contract_version":1,"op":"serve","data":{}}`,
		"another version":  `{"contract":"channel","contract_version":2,"op":"serve","data":{}}`,
		"another op":       `{"contract":"channel","contract_version":1,"op":"describe"}`,
		"two values":       string(b) + `{}`,
		"unknown field":    `{"contract":"channel","contract_version":1,"op":"serve","evil":1}`,
		"too large":        `{"contract":"channel","contract_version":1,"op":"serve","data":"` + strings.Repeat("x", MaxServeIn) + `"}`,
	} {
		if _, err := ReadServeIn(strings.NewReader(raw)); err == nil {
			t.Errorf("%s: taken", name)
		}
	}
}

func TestCheckCan(t *testing.T) {
	for _, tc := range []struct {
		can []string
		ok  bool
	}{
		{[]string{CanQuestion, CanDecision, CanCommand, CanNotice}, true},
		{[]string{CanNotice}, true},
		{[]string{CanQuestion}, false},
		{[]string{CanDecision}, false},
		{[]string{CanQuestion, CanDecision, "approve"}, false},
	} {
		d := &plugin.Description{ID: Telegram, Can: tc.can}
		if err := CheckCan(d); (err == nil) != tc.ok {
			t.Errorf("%v: %v", tc.can, err)
		}
	}
	if CanApprove(&plugin.Description{Can: []string{CanNotice}}) || !CanApprove(&plugin.Description{Can: []string{CanQuestion, CanDecision}}) {
		t.Fatal("CanApprove")
	}
}

func TestServeInFor(t *testing.T) {
	l := &config.Listener{Path: "/etc/pullgate/listener.toml", TokenFile: "/run/credentials/x/bot-token", Instances: []string{"config-repo", "other", "config-repo"},
		SpoolDir: "/var/spool/pullgate", StateFile: "/var/lib/pullgate-listener/state.json",
		Channels:  []config.Channel{{Name: "telegram", Plugin: Telegram, Settings: map[string]any{"chat_id": int64(5)}}},
		Approvers: []config.Approver{{Name: "owner", Channel: "telegram", ID: "1", Update: true}, {Name: "other", Channel: "elsewhere", ID: "2"}}}
	in, err := ServeInFor(l, "telegram")
	if err != nil || len(in.Approvers) != 1 || in.Approvers[0].ID != "1" || string(in.Settings) != `{"chat_id":5}` || in.SecretFile != l.TokenFile || len(in.Instances) != 2 {
		t.Fatalf("%+v %v", in, err)
	}
	if in.HostCheck {
		t.Fatal("host_check is set with no [host_check] table")
	}
	l.HostCheck = &config.HostCheck{Command: []string{"/usr/local/sbin/host-check"}}
	if in, err := ServeInFor(l, "telegram"); err != nil || !in.HostCheck {
		t.Fatalf("a [host_check] table: %+v %v", in, err)
	}
	if in.AddFields {
		t.Fatal("add_fields is set with [add] telegram off")
	}
	l.Add.Telegram = true
	if in, err := ServeInFor(l, "telegram"); err != nil || !in.AddFields {
		t.Fatalf("[add] telegram = true: %+v %v", in, err)
	}
	if _, err := ServeInFor(l, "missing"); err == nil {
		t.Fatal("an unknown channel")
	}
	// A second channel never gets the secret of the first.
	l.Channels = append(l.Channels, config.Channel{Name: "tg2", Plugin: Telegram, User: "pullgate-tg2"})
	t.Setenv("CREDENTIALS_DIRECTORY", "/run/credentials/pullgate-channel@tg2.service")
	in, err = ServeInFor(l, "tg2")
	if err != nil || in.SecretFile != "/run/credentials/pullgate-channel@tg2.service/bot-token" || in.SpoolDir != "/var/spool/pullgate/_channels/2" ||
		in.StateFile != "/var/lib/pullgate-channel-tg2/state.json" || len(in.Approvers) != 0 {
		t.Fatalf("%+v %v", in, err)
	}
	if in.HostCheck {
		t.Fatal("the notices of the host check go only to the first channel")
	}
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	if in, err = ServeInFor(l, "tg2"); err != nil || in.SecretFile != "" {
		t.Fatalf("without a credential or secret_file, no secret: %+v %v", in, err)
	}
	l.Channels[1].SecretFile = "/etc/pullgate/tg2-token"
	if in, err = ServeInFor(l, "tg2"); err != nil || in.SecretFile != "/etc/pullgate/tg2-token" {
		t.Fatalf("%+v %v", in, err)
	}
}
