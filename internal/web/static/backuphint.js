/* The hints above all pages except the manual: a reminder to download a backup (SPEC 9) and,
   above it, invalid settings replaced at the start (SPEC 4). Asked when the page is loaded;
   load after i18n.js. */
(function() {
  function el(tag, cls, text) {
    var e = document.createElement(tag);
    if (cls) e.className = cls;
    if (text) e.textContent = text;
    return e;
  }
  // The block goes directly under the head: on the live page into the side column, on pages
  // with a plain main element to its top, so that it has the same width as the page.
  function place(box) {
    var top = document.querySelector(".side > .top");
    if (top) { top.after(box); return; }
    var head = document.querySelector("header.nav"), main = document.querySelector("main");
    if (main && !document.getElementById("main")) { main.prepend(box); return; }
    box.classList.add("alone"); // detail page: its main element is a two-column layout
    if (head) head.after(box);
  }
  // The answers arrive in any order; the settings hint stays the upper one.
  function add(box) {
    place(box);
    var bad = document.querySelector(".setproblems"), backup = document.querySelector(".bkhint:not(.setproblems)");
    if (bad && backup) backup.before(bad);
  }
  // backupDownload starts a download of the backup under a new token and returns the token.
  // The browser does not tell the page when the server is done preparing or has failed, so the
  // settings page asks /api/backup/job for this token (SPEC 8). It hears of every download
  // by the event "backupdownload" (detail: the token), also of one started by this hint.
  window.backupDownload = function() {
    var token = "", chars = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789";
    var r = new Uint8Array(20);
    (window.crypto || window.msCrypto).getRandomValues(r);
    for (var i = 0; i < r.length; i++) token += chars.charAt(r[i] % chars.length);
    var a = el("a");
    a.href = "/api/backup?token=" + token; a.download = "";
    document.body.appendChild(a); a.click(); a.remove();
    document.dispatchEvent(new CustomEvent("backupdownload", { detail:token }));
    return token;
  };
  function dismiss() {
    fetch("/api/backup/reminder/dismiss", { method:"POST", headers:{ "Content-Type":"application/json" }, body:"{}" })
      .catch(function(e) { console.error(e); });
  }
  function show(r) {
    var box = el("div", "panel bkhint"), text = el("div", "txt"), btns = el("div", "btns");
    var get = el("button", "primary", t("settings.dbs.download")), no = el("button", "", t("hint.backup.dismiss"));
    get.type = no.type = "button";
    get.onclick = function() { box.remove(); window.backupDownload(); };
    no.onclick = function() { box.remove(); dismiss(); };
    text.append(el("b", "bad", r.days == null ? t("hint.backup.never") : t("hint.backup.days", { n:I18N.num(r.days) })),
      el("div", "mut", t("hint.backup.why")));
    btns.append(get, no);
    box.append(text, btns);
    add(box);
  }
  function showProblems(r) {
    var box = el("div", "panel bkhint setproblems"), text = el("div", "txt"), btns = el("div", "btns");
    text.append(el("b", "bad", t("hint.settings.title")));
    r.problems.forEach(function(p) { text.append(el("div", "mut", p)); });
    var a = el("a", "", t("nav.settings"));
    a.href = "settings.html";
    btns.append(a);
    box.append(text, btns);
    add(box);
  }
  // refreshSettingsHint asks again, on load and after the settings were saved. The settings
  // page learns the number by the event "settingsproblems".
  window.refreshSettingsHint = function() {
    return I18N.ready.then(function() {
      return fetch("/api/config/problems").then(function(r) { return r.ok ? r.json() : null; });
    }).then(function(r) {
      if (!r) return;
      var old = document.querySelector(".setproblems");
      if (old) old.remove();
      window.settingsProblemCount = r.count;
      if (r.count) showProblems(r);
      document.dispatchEvent(new CustomEvent("settingsproblems"));
    }).catch(function(e) { console.error(e); });
  };
  window.refreshSettingsHint();
  I18N.ready.then(function() {
    return fetch("/api/backup/reminder").then(function(r) { return r.ok ? r.json() : null; });
  }).then(function(r) { if (r && r.due) show(r); }).catch(function(e) { console.error(e); });
})();
