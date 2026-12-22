"use strict";
const $ = (id) => document.getElementById(id);
const make = (tag, props = {}, ...children) => {
  const element = Object.assign(document.createElement(tag), props);
  element.append(...children);
  return element;
};

let language = localStorage.getItem("language") || (navigator.language.startsWith("de") ? "de" : "en");
let t = TEXT[language] || TEXT.en;
let state = {};
let students = [];

class Refused extends Error {}

async function ask(path, body) {
  let response;
  try {
    const options = body === undefined ? {} : { method: "POST", body: body instanceof Blob ? body : JSON.stringify(body) };
    response = await fetch("/control/" + path, options);
  } catch {
    throw new Refused(t.errors.offline);
  }
  const answer = response.status === 204 ? null : await response.json().catch(() => ({ error: "server" }));
  if (response.ok) return answer;
  if (answer.error === "signed_out") start();
  const text = t.errors[answer.error] || answer.message || t.errors.server;
  throw new Refused((answer.who ? answer.who + ": " : "") + (typeof text === "function" ? text(answer.seconds) : text));
}

let hideMessage;
function say(text) {
  $("message").textContent = text;
  $("message").hidden = false;
  clearTimeout(hideMessage);
  hideMessage = setTimeout(() => ($("message").hidden = true), 6000);
}

// Runs an action with its button switched off, and shows what went wrong.
async function run(button, action, show = say) {
  if (button) button.disabled = true;
  try {
    await action();
  } catch (error) {
    if (!(error instanceof Refused)) console.error(error);
    show(error instanceof Refused ? error.message : t.errors.server);
  } finally {
    if (button) button.disabled = false;
  }
}

const day = (seconds) => new Date(seconds * 1000).toLocaleDateString(language);
const size = (bytes) => bytes < 2 ** 30
  ? Math.ceil(bytes / 2 ** 20) + " MB"
  : (bytes / 2 ** 30).toLocaleString(language, { maximumFractionDigits: 1 }) + " GB";

/* ---------- Dialogs ---------- */

function open(title, body, ...buttons) {
  const dialog = $("dialog");
  dialog.querySelector("h2").textContent = title;
  dialog.querySelector(".body").replaceChildren(...body);
  dialog.querySelector(".error").textContent = "";
  dialog.querySelector(".buttons").replaceChildren(...buttons);
  if (!dialog.open) dialog.showModal();
}
const closeDialog = () => $("dialog").close();
const cancelButton = (text = t.cancel) => make("button", { type: "button", textContent: text, onclick: closeDialog });

// Enter in a field presses the main button. The dialog only closes when the action worked.
$("dialog").addEventListener("keydown", (event) => {
  if (event.key !== "Enter" || event.target.tagName !== "INPUT") return;
  event.preventDefault();
  $("dialog").querySelector("button.main")?.click();
});

function actionButton(text, action, look = "main") {
  const button = make("button", { type: "button", textContent: text, className: look });
  button.onclick = () => run(button, action, (error) => ($("dialog").querySelector(".error").textContent = error));
  return button;
}

const confirmAction = (title, text, action, look = "main") =>
  open(title, [make("p", { textContent: text })], cancelButton(), actionButton(title, action, look));

const field = (label, props = {}) => {
  const input = make("input", { autocomplete: "off", ...props });
  return [input, make("label", {}, make("span", { textContent: label }), input)];
};

function showCodes(codes, note = "") {
  const slips = codes.map((c) => make("div", { className: "slip" },
    make("p", { textContent: `${c.name} (${c.username})${c.class ? ", " + c.class : ""}` }),
    ...(state.address ? [make("p", { textContent: `${t.server}: ${state.address}` })] : []),
    make("p", {}, `${t.code}: `, make("code", { textContent: c.code })),
    make("p", { className: "quiet", textContent: `${t.validUntil} ${day(c.expiresAt)}` })));
  open(t.codesTitle(codes.length), [make("p", { className: "hint", textContent: note }), make("p", { className: "hint", textContent: t.codesHint }), ...slips],
    make("button", { type: "button", textContent: t.print, onclick: () => print() }), cancelButton(t.close));
}

/* ---------- Students ---------- */

function status(s) {
  if (s.closesAt) return t.closing(day(s.closesAt));
  if (s.joined) return t.active;
  return s.codeUntil ? t.waiting : t.expired;
}

function showStudents() {
  const words = $("search").value.toLowerCase().split(/\s+/);
  const shown = students.filter((s) => words.every((w) => `${s.name} ${s.username} ${s.class}`.toLowerCase().includes(w)));
  $("count").textContent = t.count(shown.length);
  $("empty").hidden = students.length > 0;
  document.querySelector(".scroll").hidden = students.length === 0;
  $("list").replaceChildren(...shown.map((s) => make("tr", {},
    ...[s.name, s.username, s.class, t.used(size(s.usedBytes), size(s.limitBytes)), status(s)].map((text) => make("td", { textContent: text })),
    make("td", {}, make("button", { textContent: t.manage, ariaLabel: `${t.manage}: ${s.name}`, onclick: () => manage(s) })))));
}

async function load() {
  students = await ask("students");
  showStudents();
}

function addStudent() {
  const [name, nameLabel] = field(t.name, { maxLength: 100 });
  const [username, usernameLabel] = field(t.username, { maxLength: 64, autocapitalize: "none", spellcheck: false });
  const [group, groupLabel] = field(`${t.class} (${t.optional})`, { maxLength: 40 });
  const [limit, limitLabel] = field(`${t.limit} (${t.optional})`, { placeholder: size(state.defaultLimitBytes) });
  open(t.addStudent, [nameLabel, usernameLabel, groupLabel, limitLabel], cancelButton(), actionButton(t.add, async () => {
    const code = await ask("students", { name: name.value, username: username.value, class: group.value, limit: limit.value });
    showCodes([code]);
    await load();
  }));
}

async function importFile(file) {
  const result = await ask("import", file);
  const note = result.closing.length ? t.stillClosing(result.closing.join(", ")) : "";
  if (result.codes.length) showCodes(result.codes, note);
  else if (note) open(t.importedTitle, [make("p", { textContent: note })], cancelButton(t.close));
  say(t.imported(result.codes.length, result.updated));
  await load();
}

function manage(s) {
  const path = `students/${s.id}/`;
  const does = (action) => async () => { await action(); await load(); };
  const newCode = does(async () => showCodes([await ask(path + "code", {})]));
  const item = (text, onclick, look = "") => make("button", { type: "button", textContent: text, onclick, className: look });
  const items = [];
  if (s.closesAt) {
    items.push(actionButton(t.reopen, does(async () => { await ask(path + "reopen", {}); closeDialog(); }), ""));
  }
  items.push(s.joined
    ? item(t.resetPassword, () => confirmAction(t.resetPassword, t.resetAsk(s.name), newCode))
    : actionButton(t.newCode, newCode, ""));
  if (!s.closesAt) {
    items.push(item(t.changeLimit, () => {
      const [limit, label] = field(t.limit, { value: size(s.limitBytes) });
      open(`${t.changeLimit}: ${s.name}`, [label], cancelButton(),
        actionButton(t.save, does(async () => { await ask(path + "limit", { limit: limit.value }); closeDialog(); })));
      limit.select();
    }));
  }
  if (s.devices) {
    items.push(item(t.signOutDevices(s.devices), () => confirmAction(t.signOutDevices(s.devices), t.signOutAsk(s.name),
      does(async () => { await ask(path + "signout", {}); closeDialog(); say(t.signedOut); }))));
  }
  if (!s.closesAt) {
    items.push(item(t.remove, () => confirmAction(t.remove, s.joined ? t.removeAsk(s.name) : t.removeUnused(s.name),
      does(async () => { await ask(path + "close", {}); closeDialog(); }), "bad"), "bad"));
  }
  open(s.name, [make("p", { className: "quiet", textContent: `${s.username} · ${status(s)}` }), make("div", { className: "menu" }, ...items)], cancelButton(t.close));
}

/* ---------- Start, sign in, language ---------- */

function translate() {
  t = TEXT[language] || TEXT.en;
  document.documentElement.lang = language;
  $("language").value = language;
  for (const e of document.querySelectorAll("[data-t]")) e.textContent = t[e.dataset.t];
  for (const e of document.querySelectorAll("[data-t-placeholder]")) e.placeholder = e.ariaLabel = t[e.dataset.tPlaceholder];
  showStudents();
}

async function start() {
  await run(null, async () => {
    state = await ask("state");
    $("school").textContent = document.title = state.name;
    for (const screen of ["setup", "login", "ready"]) $(screen).hidden = state.screen !== screen;
    $("storage").hidden = state.storage !== "unavailable";
    $("logout").hidden = state.screen !== "ready";
    $("version").textContent = state.version ? `NoteTake server ${state.version} ·` : "";
    if (state.screen === "ready") return load();
    // Leave no names or codes on the screen after signing out.
    students = [];
    showStudents();
    closeDialog();
    $("dialog").querySelector(".body").replaceChildren();
    $(state.screen).querySelector("input").focus();
  });
}

for (const name of ["setup", "login"]) {
  $(name).addEventListener("submit", (event) => {
    event.preventDefault();
    const form = event.target;
    const given = Object.fromEntries(new FormData(form));
    if (name === "setup" && given.password !== given.repeat) return say(t.notSame);
    run(form.querySelector("button"), async () => {
      await ask(name, { code: given.code, password: given.password });
      form.reset();
      await start();
    });
  });
}
$("logout").onclick = (event) => run(event.target, async () => { await ask("logout", {}); await start(); });
$("language").onchange = (event) => {
  language = event.target.value;
  localStorage.setItem("language", language);
  translate();
};
$("search").oninput = showStudents;
$("add").onclick = addStudent;
$("import").onclick = () => $("file").click();
$("file").onchange = (event) => {
  const file = event.target.files[0];
  event.target.value = "";
  if (file) run($("import"), () => importFile(file));
};
translate();
start();
