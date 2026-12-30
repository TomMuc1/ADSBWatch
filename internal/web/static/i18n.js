/* Translations, loaded first in <head> on every page. Texts come from GET /api/i18n
   (internal/i18n/texts.tsv). ?lang=xx and ?units=yy in the page URL override the
   configured language and unit system.
   Pages run their startup code in I18N.ready.then(...). */
(function() {
  var root = document.documentElement;
  // The overrides of this page; they are passed on to the API and to links.
  var OVERRIDES = ["lang", "units"].map(function(k) { return [k, new URLSearchParams(location.search).get(k) || ""]; })
    .filter(function(o) { return o[1]; });
  var texts = {}, lang = "en";
  // The configured time zone, set before pages run; undefined = that of the browser,
  // also if it does not know the name the service uses.
  var TZ, cache = {};
  function knownZone(name) {
    try { new Intl.DateTimeFormat("en-US", { timeZone: name }); return name || undefined; } catch (e) { return undefined; }
  }

  root.classList.add("i18n-wait");
  function show() { root.classList.remove("i18n-wait"); }
  setTimeout(show, 2000); // never keep the page hidden if the API hangs

  function has(key) { return Object.prototype.hasOwnProperty.call(texts, key); }
  // A missing text returns the key. params fill {name} placeholders.
  function t(key, params) {
    var s = has(key) ? texts[key] : key;
    return s.replace(/\{([a-zA-Z0-9_]+)\}/g, function(m, name) {
      return params && params[name] != null ? String(params[name]) : m;
    });
  }
  // Plural: key.one / key.other, {n} is filled with n.
  function tn(key, n, params) {
    // 0 is singular in French and Brazilian Portuguese.
    var one = n === 1 || (n === 0 && (lang === "fr" || lang === "pt"));
    var p = { n: n };
    for (var k in params || {}) p[k] = params[k];
    return t(key + (one ? ".one" : ".other"), p);
  }

  function format(id, make) { return cache[id] || (cache[id] = make()); }
  // num formats with exactly `digits` decimals (default 0).
  function num(n, digits) {
    var d = digits || 0;
    return format("n" + d, function() {
      return new Intl.NumberFormat(I18N.locale, { minimumFractionDigits: d, maximumFractionDigits: d });
    }).format(n);
  }
  function stamp(id, ms, opts) {
    var s = format(id, function() {
      opts.timeZone = TZ;
      return new Intl.DateTimeFormat(I18N.locale, opts);
    }).format(new Date(ms));
    return lang === "en" ? s.replace(",", "") : s;
  }
  function dateTime(ms) {
    return stamp("dt", ms, { day: "2-digit", month: "2-digit", year: "numeric", hour: "2-digit", minute: "2-digit", second: "2-digit" });
  }
  function time(ms) { return stamp("t", ms, { hour: "2-digit", minute: "2-digit", second: "2-digit" }); }
  function hourMinute(ms) { return stamp("hm", ms, { hour: "2-digit", minute: "2-digit" }); }
  // day formats a calendar day given as 2026-12-31.
  function day(iso) {
    return new Intl.DateTimeFormat(I18N.locale, { timeZone:"UTC", day:"2-digit", month:"2-digit", year:"numeric" }).format(new Date(iso + "T00:00:00Z"));
  }
  function date(ms) { return stamp("d", ms, { day: "2-digit", month: "2-digit", year: "numeric" }); }

  var ATTRS = [["data-i18n-title", "title"], ["data-i18n-placeholder", "placeholder"], ["data-i18n-aria", "aria-label"]];
  // abbr formats a count: below one million in full, above with three significant digits and the
  // abbreviation of the language ("11,7 Mio.", "1,04 Mrd."); the exact number belongs in a tooltip.
  function abbr(n) {
    n = Math.round(n);
    if (Math.abs(n) < 1e6) return num(n);
    var big = Math.abs(n) >= 1e9, v = n / (big ? 1e9 : 1e6);
    function digits(x) { var a = Math.abs(x); return a >= 100 ? 0 : a >= 10 ? 1 : 2; }
    var r = Number(v.toFixed(digits(v)));
    if (!big && Math.abs(r) >= 1000) { big = true; v = n / 1e9; r = Number(v.toFixed(digits(v))); }
    return big ? t("fmt.billion", { n: num(r, digits(r)) }) : t("fmt.million", { n: num(r, digits(r)) });
  }
  // short formats with at most one decimal (5, 5.3).
  function short(n) { var r = Math.round(n * 10) / 10; return num(r, r % 1 ? 1 : 0); }

  // apply translates all marked elements below el. Unknown keys keep the HTML text.
  function apply(el) {
    el = el || document;
    Array.prototype.forEach.call(el.querySelectorAll("[data-i18n]"), function(e) {
      var k = e.getAttribute("data-i18n");
      var unit = e.getAttribute("data-i18n-unit");
      if (has(k)) e.textContent = t(k, unit ? { unit: U.sym(unit) } : null);
    });
    ATTRS.forEach(function(a) {
      Array.prototype.forEach.call(el.querySelectorAll("[" + a[0] + "]"), function(e) {
        var k = e.getAttribute(a[0]);
        if (has(k)) e.setAttribute(a[1], t(k));
      });
    });
    if (OVERRIDES.length) {
      Array.prototype.forEach.call(el.querySelectorAll('a[href$=".html"], a[href="./"]'), keepLang);
    }
  }

  // url adds the overrides of this page to a link to another page.
  function url(u) {
    OVERRIDES.forEach(function(o) {
      if (!new RegExp("[?&]" + o[0] + "=").test(u)) u += (u.indexOf("?") < 0 ? "?" : "&") + o[0] + "=" + encodeURIComponent(o[1]);
    });
    return u;
  }
  function keepLang(a) { a.setAttribute("href", url(a.getAttribute("href"))); }
  // Links created later (e.g. "Details") get the override when they are clicked.
  if (OVERRIDES.length) document.addEventListener("click", function(e) {
    var a = e.target.closest ? e.target.closest("a[href]") : null;
    if (a && /^(\.\/|[a-z]+\.html(\?|$))/.test(a.getAttribute("href"))) keepLang(a);
  }, true);

  // Alert log status: stored codes, plus the German words of older entries.
  var STATUS = { sent: "sent", gesendet: "sent", error: "error", Fehler: "error", gave_up: "gave_up", aufgegeben: "gave_up",
    suppressed: "suppressed", "unterdr\u00fcckt": "suppressed", no_recipient: "no_recipient", "kein Empf\u00e4nger": "no_recipient", mail_off: "mail_off" };
  var STATUS_CLASS = { sent: "ok", error: "bad", gave_up: "bad", suppressed: "warn", no_recipient: "warn", mail_off: "warn" };
  // alarmRule translates the rule column: codes "digest"/"system"/"summary" and the older stored words.
  function alarmRule(value) {
    if (value === "digest" || value === "Sammelmail") return t("alarms.rule.digest");
    if (value === "system" || value === "System") return t("alarms.rule.system");
    if (value === "summary") return t("alarms.rule.summary");
    return value || "";
  }
  // alarmStatus returns {text, cls} for a status value.
  function alarmStatus(value) {
    var code = STATUS[value];
    return code ? { text: t("alarms.status." + code), cls: STATUS_CLASS[code] } : { text: value || "", cls: "" };
  }

  var domReady = new Promise(function(resolve) {
    if (document.readyState === "loading") document.addEventListener("DOMContentLoaded", resolve);
    else resolve();
  });
  var loaded = fetch(url("/api/i18n"))
    .then(function(r) { if (!r.ok) throw new Error("i18n " + r.status); return r.json(); })
    .then(function(j) { texts = j.texts; lang = I18N.lang = j.lang; I18N.locale = j.locale; root.lang = j.lang; I18N.units = j.units; TZ = I18N.tz = knownZone(j.tz); I18N.tzSystem = j.tz_system; if (j.display) I18N.display = j.display; })
    .catch(function(e) { console.error(e); });

  window.I18N = {
    lang: lang, locale: "en-GB", units: "metric", tz: TZ, tzSystem: "",
    display: { labels: { name: "call", extra: "fl" } }, // replaced by the configured settings
    t: t, tn: tn, num: num, abbr: abbr, short: short, dateTime: dateTime, time: time, hourMinute: hourMinute, date: date, day: day, apply: apply, url: url, alarmStatus: alarmStatus, alarmRule: alarmRule
  };
  window.t = t;
  window.tn = tn;
  I18N.ready = Promise.all([domReady, loaded]).then(function() { apply(document); show(); });
})();
