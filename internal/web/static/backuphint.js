/* Reminder to download a backup (SPEC 9), on all pages except the manual. Asked once when
   the page is loaded; load after i18n.js. */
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
  function download() {
    var a = el("a");
    a.href = "/api/backup"; a.download = "";
    document.body.appendChild(a); a.click(); a.remove();
    document.dispatchEvent(new Event("backupdownload")); // the settings page shows the date
  }
  function dismiss() {
    fetch("/api/backup/reminder/dismiss", { method:"POST", headers:{ "Content-Type":"application/json" }, body:"{}" })
      .catch(function(e) { console.error(e); });
  }
  function show(r) {
    var box = el("div", "panel bkhint"), text = el("div", "txt"), btns = el("div", "btns");
    var get = el("button", "primary", t("settings.dbs.download")), no = el("button", "", t("hint.backup.dismiss"));
    get.type = no.type = "button";
    get.onclick = function() { box.remove(); download(); };
    no.onclick = function() { box.remove(); dismiss(); };
    text.append(el("b", "bad", r.days == null ? t("hint.backup.never") : t("hint.backup.days", { n:I18N.num(r.days) })),
      el("div", "mut", t("hint.backup.why")));
    btns.append(get, no);
    box.append(text, btns);
    place(box);
  }
  I18N.ready.then(function() {
    return fetch("/api/backup/reminder").then(function(r) { return r.ok ? r.json() : null; });
  }).then(function(r) { if (r && r.due) show(r); }).catch(function(e) { console.error(e); });
})();
