#!/usr/bin/python3 -I
"""channel-room: a made-up approval channel, for full-loop.sh.

It is a channel plugin (DESIGN.md section 30) that is not Telegram, and
uses only what sections 8 and 30 say about a channel. Its "chat" is the
folder of its settings: it writes each message to posts/N.txt, with the
choices of an open question on the first line, and reads what a person
does from the file say: "KEY|FROM|N|CHOICE". A line without the key of the
room (the channel's secret) counts for nothing.
"""

import datetime
import json
import os
import secrets
import sys
import time

ID = "example.chat/channel-room"


def describe():
    print(json.dumps({
        "id": ID, "version": "1.0.0", "contract": "channel", "contract_version": 1,
        "operations": ["describe", "serve"], "can": ["question", "decision", "notice"],
    }))


def put(folder, name, text):
    """Write a file as the spool needs it: a hidden name, then a rename."""
    tmp = os.path.join(folder, ".tmp-" + secrets.token_hex(8))
    with open(tmp, "x", encoding="utf-8") as f:
        f.write(text)
        f.flush()
        os.fsync(f.fileno())
    os.rename(tmp, os.path.join(folder, name))


class Room:
    def __init__(self, data):
        self.data = data
        if set(data["settings"]) != {"folder"}:
            sys.exit("the settings of channel-room are: folder. Fix: set it in [channel.settings]")
        self.folder = data["settings"]["folder"]
        with open(data["secret_file"], encoding="utf-8") as f:
            self.key = f.read().strip()
        if not self.key:
            sys.exit("the key of the room is empty. Fix: put it in the secret file")
        os.makedirs(os.path.join(self.folder, "posts"), exist_ok=True)
        self.state = {"next": 1, "open": {}}
        if os.path.exists(data["state_file"]):
            with open(data["state_file"], encoding="utf-8") as f:
                old = json.load(f)
            # The state of another plugin that ran here before is no use.
            if old.get("plugin") == ID:
                self.state = old

    def save(self):
        self.state["plugin"] = ID
        put(os.path.dirname(self.data["state_file"]), os.path.basename(self.data["state_file"]), json.dumps(self.state))

    def post(self, text, choices=(), number=None):
        if number is None:
            number = self.state["next"]
            self.state["next"] += 1
        put(os.path.join(self.folder, "posts"), "%d.txt" % number, "choices: %s\n%s\n" % (" ".join(choices), text))
        return number

    def show(self, inst, m):
        opened = self.state["open"]
        mine = [n for n, q in opened.items() if q["instance"] == inst and q["question"] == m.get("question")]
        if m["kind"] == "ask":
            if any(q["code"] == m["code"] for q in opened.values()):
                return  # shown before a restart
            n = self.post(m["text"], ("apply", "skip"))
            opened[str(n)] = {"instance": inst, "question": m["question"], "code": m["code"], "expires": m["expires"], "approvers": m.get("approvers") or []}
        elif m["kind"] == "edit" and mine:
            self.post(m["text"], number=int(mine[0]))
            del opened[mine[0]]
        else:
            self.post(m["text"])

    def outbox(self):
        for inst in self.data["instances"] + ["_update", "_reboot", "_add"]:
            base = os.path.join(self.data["spool_dir"], inst)
            for name in sorted(os.listdir(os.path.join(base, "outbox"))):
                if name.startswith("."):
                    continue
                path = os.path.join(base, "outbox", name)
                with open(path, encoding="utf-8") as f:
                    self.show(inst, json.load(f))
                self.save()
                if not inst.startswith("_"):
                    put(os.path.join(base, "receipts"), name, "sent\n")
                os.remove(path)

    def said(self):
        path = os.path.join(self.folder, "say")
        if not os.path.exists(path):
            return
        with open(path, encoding="utf-8") as f:
            key, who, number, choice = f.read().strip().split("|")
        os.remove(path)
        q = self.state["open"].get(number)
        known = {a["id"] for a in self.data["approvers"]}
        if not secrets.compare_digest(key, self.key) or q is None or choice not in ("apply", "skip") or who not in known or who not in q["approvers"]:
            print("refused a choice", file=sys.stderr, flush=True)
            return
        if datetime.datetime.now(datetime.timezone.utc) >= datetime.datetime.fromisoformat(q["expires"].replace("Z", "+00:00")):
            print("refused a choice: the question expired", file=sys.stderr, flush=True)
            return
        # One decision for one question: closed and saved before root gets it.
        del self.state["open"][number]
        self.save()
        with open(os.path.join(self.folder, "posts", number + ".txt"), encoding="utf-8") as f:
            text = f.read().split("\n", 1)[1].rstrip("\n")
        self.post(text + "\nchosen: " + choice, number=int(number))
        put(os.path.join(self.data["spool_dir"], q["instance"], "inbox"), "%020d-%s.json" % (time.time_ns(), secrets.token_hex(8)),
            json.dumps({"question_id": q["code"], "action": choice, "approver": who}))


def main():
    request = json.load(sys.stdin)
    if request["contract"] != "channel" or request["contract_version"] != 1 or request["op"] != sys.argv[1]:
        sys.exit("not a request of the channel contract 1")
    if sys.argv[1] == "describe":
        describe()
        return
    if sys.argv[1] != "serve" or os.geteuid() == 0:
        sys.exit("channel-room runs only serve, and never as root")
    os.umask(0o077)
    room = Room(request["data"])
    print("listening", file=sys.stderr, flush=True)
    while True:
        room.outbox()
        room.said()
        time.sleep(0.2)


main()
