"use strict";

const $ = (id) => document.getElementById(id);

const state = { file: null, tab: "text" };

/* ---------------- tabs ---------------- */

const GO_LABEL = { text: "Create paste", file: "Upload" };

for (const btn of document.querySelectorAll(".tab")) {
  btn.addEventListener("click", () => {
    for (const t of document.querySelectorAll(".tab")) {
      const on = t === btn;
      t.setAttribute("aria-selected", String(on));
      $(t.getAttribute("aria-controls")).classList.toggle("active", on);
    }
    state.tab = btn.id === "tab-file" ? "file" : "text";
    $("go").textContent = GO_LABEL[state.tab];
    $("go").disabled = state.tab === "file" && !state.file;
    if (state.tab === "text") $("text").focus();
  });
}

/* ---------------- result rendering ---------------- */

function fail(msg) {
  const e = $("err");
  e.textContent = msg;
  e.classList.add("show");
}

function clearFail() {
  $("err").classList.remove("show");
}

function showResult(data) {
  clearFail();
  $("url").value = data.url;
  $("result").classList.add("show");

  const bits = [];
  bits.push(`<b>${data.size}</b> bytes`);
  bits.push(`<b>${data.mime}</b>`);
  bits.push(data.kind === "file" ? "downloads" : "viewable");
  bits.push(data.expires_at ? `expires <b>${new Date(data.expires_at).toLocaleString()}</b>` : "<b>permanent</b>");
  $("meta").innerHTML = bits.join(" &middot; ");

  if (data.delete_token) {
    $("token").textContent = data.delete_token;
    $("warn").hidden = false;
  } else {
    $("warn").hidden = true;
  }

  $("url").select();
}

function busy(on) {
  $("go").disabled = on;
}

/* ---------------- custom link ---------------- */

// Show the host in front of the input so it reads as a full url.
$("prefix").textContent = (location.host || "localhost") + "/";

const slugInput = $("slug");

// The server is the authority on what is valid; this only stops obviously
// wrong characters from reaching it.
slugInput.addEventListener("input", () => {
  const cleaned = slugInput.value.replace(/[^A-Za-z0-9_-]/g, "-");
  if (cleaned !== slugInput.value) {
    const pos = slugInput.selectionStart;
    slugInput.value = cleaned;
    slugInput.setSelectionRange(pos, pos);
  }
  clearFail();
});

const expiry = () => {
  const el = document.querySelector('input[name="expiry"]:checked');
  return el ? el.value : "never";
};

function query() {
  const p = new URLSearchParams();
  p.set("expire", expiry());
  p.set("meta", "1");
  const slug = slugInput.value.trim();
  if (slug) p.set("slug", slug);
  return "?" + p.toString();
}

/* ---------------- create ---------------- */

async function send(body, isFile) {
  const res = await fetch(query(), {
    method: "POST",
    body,
    headers: isFile ? undefined : { "Content-Type": "application/octet-stream" },
  });
  const text = await res.text();
  if (!res.ok) throw new Error(text.trim() || `HTTP ${res.status}`);
  return JSON.parse(text);
}

async function create() {
  const isFile = state.tab === "file";

  if (isFile) {
    if (!state.file) return fail("pick a file first");
    const fd = new FormData();
    fd.append("file", state.file, state.file.name);
    return send(fd, true);
  }

  const body = $("text").value;
  if (!body.trim()) return fail("nothing to paste");
  return send(new Blob([body]), false);
}

$("go").addEventListener("click", async () => {
  busy(true);
  clearFail();
  try {
    const data = await create();
    showResult(data);
    slugInput.value = "";
    if (state.tab === "text") {
      $("text").value = "";
    } else {
      resetFile();
    }
  } catch (e) {
    fail(e.message);
  } finally {
    busy(state.tab === "file" && !state.file);
  }
});

$("text").addEventListener("keydown", (e) => {
  if ((e.metaKey || e.ctrlKey) && e.key === "Enter") $("go").click();
});

/* ---------------- files ---------------- */

const drop = $("drop");
const fileInput = $("file");

drop.addEventListener("click", () => fileInput.click());
drop.addEventListener("keydown", (e) => {
  if (e.key === "Enter" || e.key === " ") {
    e.preventDefault();
    fileInput.click();
  }
});

for (const ev of ["dragenter", "dragover"]) {
  drop.addEventListener(ev, (e) => {
    e.preventDefault();
    drop.classList.add("over");
  });
}
for (const ev of ["dragleave", "drop"]) {
  drop.addEventListener(ev, (e) => {
    e.preventDefault();
    drop.classList.remove("over");
  });
}
drop.addEventListener("drop", (e) => {
  const f = e.dataTransfer.files && e.dataTransfer.files[0];
  if (f) pick(f);
});

fileInput.addEventListener("change", () => {
  if (fileInput.files && fileInput.files[0]) pick(fileInput.files[0]);
});

function pick(f) {
  state.file = f;
  $("drop-label").textContent = f.name;
  $("drop-hint").textContent = humanBytes(f.size);
  $("go").disabled = false;
  clearFail();
}

function resetFile() {
  state.file = null;
  $("drop-label").textContent = "Drop a file, or click to browse";
  $("drop-hint").textContent = "up to 100 MiB";
  fileInput.value = "";
  $("go").disabled = state.tab === "file";
}

function humanBytes(n) {
  if (n < 1024) return `${n} B`;
  const u = ["KiB", "MiB", "GiB", "TiB"];
  let i = -1;
  do { n /= 1024; i++; } while (n >= 1024 && i < u.length - 1);
  return `${n.toFixed(1)} ${u[i]}`;
}

/* ---------------- copy ---------------- */

$("copy").addEventListener("click", async () => {
  const btn = $("copy");
  const val = $("url").value;
  try {
    await navigator.clipboard.writeText(val);
  } catch {
    $("url").select();
    document.execCommand("copy");
  }
  btn.textContent = "copied";
  btn.classList.add("done");
  setTimeout(() => {
    btn.textContent = "copy";
    btn.classList.remove("done");
  }, 1400);
});

$("url").addEventListener("click", () => $("url").select());
