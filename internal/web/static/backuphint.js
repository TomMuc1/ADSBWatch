/* The dot at "Settings" in the menu (SPEC 8), the only sign on all pages: red while a database is damaged or cannot be used,
   yellow for what needs a look (settings replaced at the start, little space, the conversion of the figures
   of the previous version, a backup that is due), blue for a new version, green after a backup. The reasons are its tooltip; the
   settings page shows them at the fields. Asked when the page is loaded; load after i18n.js. */
(function() {
  function el(tag, cls, text) {
    var e = document.createElement(tag);
    if (cls) e.className = cls;
    if (text) e.textContent = text;
    return e;
  }
  // backupDownload starts a download of the backup under a new token and returns the token.
  // The browser does not tell the page when the server is done preparing or has failed, so the
  // settings page asks /api/backup/job for this token (SPEC 8). It hears of it by the
  // event "backupdownload" (detail: the token).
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
  // What the dot tells, by the request it comes from: lists of [level, text], see LEVELS. window.hints keeps the
  // answers for the settings page, which hears of new ones by the event "hintschanged".
  var LEVELS = ["ok", "new", "warn", "bad"], reasons = {};
  window.hints = {};
  function tell(name, answer, list) {
    window.hints[name] = answer; reasons[name] = list;
    showDot();
    document.dispatchEvent(new CustomEvent("hintschanged"));
  }
  // The dot, like all others on the pages, is an element of its own in the menu item. The worst reason gives the
  // color; that all is well is only said when nothing else is to be said.
  function showDot() {
    var item = document.querySelector('header.nav [data-i18n="nav.settings"], .top [data-i18n="nav.settings"]');
    if (!item) return;
    var old = item.querySelector(".bkdot"), all = [].concat.apply([], Object.keys(reasons).map(function(k) { return reasons[k]; }));
    if (old) old.remove();
    item.removeAttribute("title");
    if (!all.length) return;
    var worst = Math.max.apply(null, all.map(function(r) { return r[0]; }));
    var why = all.filter(function(r) { return r[0] || !worst; }).sort(function(a, b) { return b[0] - a[0]; }).map(function(r) { return r[1]; });
    var dot = el("span", "dot bkdot " + LEVELS[worst]);
    dot.setAttribute("role", "img"); dot.setAttribute("aria-label", why.join(". "));
    item.title = why.join("\n");
    item.append(dot);
  }
  // backupDue says why a backup is due.
  window.backupDue = function(r) { return r.days == null ? t("settings.dbs.due_never") : t("settings.dbs.due_days", { n:I18N.num(r.days) }); };
  // refreshBackupDot asks for the state, shows it and resolves with it (null if there is none).
  window.refreshBackupDot = function() {
    return I18N.ready.then(function() {
      return fetch("/api/backup/reminder").then(function(r) { return r.ok ? r.json() : null; });
    }).then(function(r) {
      if (r) tell("backup", r, r.state === "due" ? [[2, window.backupDue(r)]]
        : r.state === "ok" ? [[0, t("settings.dbs.last_download", { date:I18N.date(r.last_download) })]] : []);
      return r;
    });
  };
  // refreshSettingsHint asks again, on load and after the settings were saved.
  window.refreshSettingsHint = function() {
    return I18N.ready.then(function() {
      return fetch("/api/config/problems").then(function(r) { return r.ok ? r.json() : null; });
    }).then(function(r) { if (r) tell("problems", r, r.count ? [[2, t("hint.settings.title")]] : []); })
      .catch(function(e) { console.error(e); });
  };
  window.refreshSettingsHint();
  // What goes on after an update; the event "figureswork" tells the pages of the figures about it, also when it
  // is over. Asked again while something goes on.
  // askFiguresWork asks anew (a page that waits for its figures).
  var working = "", workTimer = null;
  function work() {
    clearTimeout(workTimer);
    I18N.ready.then(function() {
      return fetch("/api/figures/convert").then(function(r) { return r.ok ? r.json() : null; });
    }).then(function(r) {
      if (!r) return;
      tell("convert", r, r.converting ? [[2, t("hint.converting.title")]] : r.failed ? [[2, t("hint.convert.title")]] : []);
      var now = r.converting ? "converting" : r.preparing ? "preparing" : "";
      if (now !== working) document.dispatchEvent(new CustomEvent("figureswork", { detail:now }));
      working = now;
      if (now || r.jobs.length) workTimer = setTimeout(work, 5000);
    }).catch(function(e) { console.error(e); if (working) workTimer = setTimeout(work, 5000); });
  }
  window.askFiguresWork = work;
  // workValue says how far a job (store.Job) is.
  window.workValue = function(j) {
    return j.total ? t("work.of", { n:I18N.num(j.done), total:I18N.num(j.total) }) : I18N.num(j.done);
  };
  work();
  // refreshWarnings asks again, on load and after a database was cleared or a new version was looked for.
  window.refreshWarnings = function() {
    return I18N.ready.then(function() {
      return fetch("/api/warnings").then(function(r) { return r.ok ? r.json() : null; });
    }).then(function(w) {
      if (w) tell("warnings", w, (w.damaged || []).map(function(name) { return [3, t("hint.damage.title", { name:name })]; })
        .concat((w.unusable || []).map(function(name) { return [3, t("hint.unusable.title", { name:name })]; }))
        .concat(w.space ? [[2, t("hint.space.title")]] : [])
        .concat(w.new_version ? [[1, t("settings.update.new", { version:w.new_version })]] : []));
    }).catch(function(e) { console.error(e); });
  };
  window.refreshWarnings();
  window.refreshBackupDot().catch(function(e) { console.error(e); });
})();
