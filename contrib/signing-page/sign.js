// The signing page of pullgate (DESIGN.md section 30, "The signing
// page"). A static file on an https origin that the owner controls; it
// talks to no server. The record and the text come in the fragment of
// the link (after #), which the browser does not send. The page shows
// them, checks the text against text_sha256, computes the challenge
// itself from the record, and asks the passkey to sign it. The result is
// a short text that the approver sends to the chat of the question (or
// pastes into "pullgate approver add" for a new passkey).
"use strict";

// --- pure functions (tested by signing_page_test.go with node) ---

const PREFIX = "pullgate-approval-v1\n";
const SIGNED_PREFIX = "pullgate-signed-v1:";
const PASSKEY_PREFIX = "pullgate-passkey-v1:";

function b64urlDecode(s) {
  s = s.replace(/-/g, "+").replace(/_/g, "/");
  while (s.length % 4) s += "=";
  const bin = atob(s);
  const out = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
  return out;
}

function b64urlEncode(bytes) {
  let bin = "";
  const b = new Uint8Array(bytes);
  for (let i = 0; i < b.length; i++) bin += String.fromCharCode(b[i]);
  return btoa(bin).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}

function concat(...parts) {
  const n = parts.reduce((a, p) => a + p.length, 0);
  const out = new Uint8Array(n);
  let o = 0;
  for (const p of parts) { out.set(p, o); o += p.length; }
  return out;
}

function hex(buf) {
  return Array.from(new Uint8Array(buf)).map((x) => x.toString(16).padStart(2, "0")).join("");
}

// challenge is SHA-256("pullgate-approval-v1\n" + RECORD + "\n" + ACTION),
// over the exact bytes of the record in the link.
async function challenge(recordBytes, action) {
  const enc = new TextEncoder();
  const data = concat(enc.encode(PREFIX), recordBytes, enc.encode("\n" + action));
  return new Uint8Array(await crypto.subtle.digest("SHA-256", data));
}

// parseFragment reads "#r=...&t=...&rp=..." or "#reg=...".
function parseFragment(hash) {
  const p = new URLSearchParams(hash.replace(/^#/, ""));
  if (p.has("reg")) {
    return { reg: JSON.parse(new TextDecoder().decode(b64urlDecode(p.get("reg")))) };
  }
  if (!p.has("r") || !p.has("t") || !p.has("rp")) throw new Error("the link is not complete");
  const recordBytes = b64urlDecode(p.get("r"));
  const record = JSON.parse(new TextDecoder("utf-8", { fatal: true }).decode(recordBytes));
  const textBytes = b64urlDecode(p.get("t"));
  return { recordBytes, record, textBytes, rpId: p.get("rp") };
}

// checkText is true when the text is the one of the record.
async function checkText(record, textBytes) {
  return hex(await crypto.subtle.digest("SHA-256", textBytes)) === record.text_sha256;
}

// --- the page ---

function el(id) { return document.getElementById(id); }

function fail(msg) {
  el("error").textContent = msg;
  el("error").hidden = false;
}

function showResult(help, text) {
  el("result-help").textContent = help;
  el("out").value = text;
  el("result").hidden = false;
  el("copy").onclick = () => { el("out").select(); navigator.clipboard.writeText(text).catch(() => {}); };
}

function row(name, value) {
  const tr = document.createElement("tr");
  const a = document.createElement("td");
  const b = document.createElement("td");
  a.textContent = name;
  b.textContent = value;
  tr.append(a, b);
  el("fields").append(tr);
}

async function sign(f, action) {
  const ch = await challenge(f.recordBytes, action);
  const cred = await navigator.credentials.get({ publicKey: {
    challenge: ch, rpId: f.rpId, userVerification: "required", timeout: 120000,
  } });
  const r = cred.response;
  const out = {
    question_id: f.record.question_id, action,
    credential_id: b64urlEncode(cred.rawId),
    client_data_json: b64urlEncode(r.clientDataJSON),
    authenticator_data: b64urlEncode(r.authenticatorData),
    signature: b64urlEncode(r.signature),
  };
  showResult("Signed " + action + ". Copy this text and send it to the chat of the question:",
    SIGNED_PREFIX + b64urlEncode(new TextEncoder().encode(JSON.stringify(out))));
}

async function showQuestion(f) {
  const r = f.record;
  if (!(await checkText(r, f.textBytes))) {
    fail("The text in the link is not the text of the question (text_sha256). Do not sign.");
    return;
  }
  if (r.kind === "commit") {
    el("what").textContent = "Apply a commit to " + r.instance + " on " + r.host + "?";
    row("instance", r.instance);
    row("commit (full SHA)", r.sha);
    row("applied now", r.old_sha || "(none)");
  } else if (r.kind === "update") {
    el("what").textContent = "Update pullgate on " + r.host + " to " + r.version + "?";
    row("version", r.version);
    row("installed now", r.installed);
    row("file SHA-256", r.file_sha256);
  } else {
    fail("Unknown kind of question. Do not sign.");
    return;
  }
  row("host", r.host);
  row("asked", r.asked);
  row("expires", r.expires);
  row("question", r.question_id);
  el("text").textContent = new TextDecoder().decode(f.textBytes);
  if (Date.parse(r.expires) <= Date.now()) {
    fail("This question has expired. Ask again on the host.");
    return;
  }
  for (const a of r.actions) {
    const b = document.createElement("button");
    b.type = "button";
    b.textContent = "Sign " + a;
    b.onclick = () => sign(f, a).catch((e) => fail("Not signed: " + e.message));
    el("actions").append(b);
  }
  el("question").hidden = false;
}

function showRegister(reg) {
  el("user").textContent = reg.user;
  el("register").hidden = false;
  el("make").onclick = async () => {
    try {
      const cred = await navigator.credentials.create({ publicKey: {
        challenge: b64urlDecode(reg.challenge),
        rp: { id: reg.rp_id, name: "pullgate" },
        user: { id: b64urlDecode(reg.user_id), name: reg.user, displayName: reg.user },
        pubKeyCredParams: [{ type: "public-key", alg: -7 }, { type: "public-key", alg: -8 }],
        authenticatorSelection: { userVerification: "required", residentKey: "required", requireResidentKey: true },
        attestation: "none", timeout: 120000,
      } });
      const out = {
        client_data_json: b64urlEncode(cred.response.clientDataJSON),
        attestation_object: b64urlEncode(cred.response.attestationObject),
      };
      showResult("Copy this text and paste it into pullgate approver add on the host:",
        PASSKEY_PREFIX + b64urlEncode(new TextEncoder().encode(JSON.stringify(out))));
    } catch (e) {
      fail("No passkey was made: " + e.message);
    }
  };
}

if (typeof document !== "undefined") {
  (async () => {
    try {
      const f = parseFragment(location.hash);
      if (f.reg) showRegister(f.reg); else await showQuestion(f);
    } catch (e) {
      fail("This link is not valid: " + e.message);
    }
  })();
}

if (typeof module !== "undefined") {
  module.exports = { challenge, parseFragment, checkText, b64urlDecode, b64urlEncode, hex };
}
