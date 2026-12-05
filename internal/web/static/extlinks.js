"use strict";
/* Links from callsign, registration and hex code to external services. The addresses are templates
   from the settings (display.links). Nothing is loaded from there; only a click sends anything.
   Each call takes the values known about one aircraft: { call, reg, hex }. Without a usable
   template or value the result is a plain text node. */
var ExtLink = (function() {
  var DEFAULTS = {
    call: "https://flightaware.com/live/flight/{call}",
    reg: "https://www.planespotters.net/hex/{HEX}",
    hex: "https://globe.adsbexchange.com/?icao={hex}"
  };
  function callsign(o) { return String(o.call || "").trim().toUpperCase(); }
  function text(v) { return String(v || ""); }
  // Placeholder values; "" if not usable. A hex code with a leading "~" is not a real ICAO
  // address, so there is nothing to look up.
  var VALUES = {
    call: function(o) { var c = callsign(o); return /^[A-Z0-9]{1,8}$/.test(c) ? c : ""; },
    reg: function(o) { return /^[A-Za-z0-9-]{1,10}$/.test(text(o.reg)) ? text(o.reg) : ""; },
    hex: function(o) { return /^[0-9a-fA-F]{6}$/.test(text(o.hex)) ? text(o.hex).toLowerCase() : ""; },
    HEX: function(o) { return VALUES.hex(o).toUpperCase(); }
  };
  // Address for the field, or null: empty template, a placeholder without value, not http(s).
  function address(field, o) {
    var links = (window.I18N && I18N.display && I18N.display.links) || DEFAULTS, missing = false;
    var url = text(links[field]).replace(/\{(call|reg|hex|HEX)\}/g, function(m, name) {
      var v = VALUES[name](o);
      if (!v) missing = true;
      return encodeURIComponent(v);
    });
    if (!url || missing) return null;
    try {
      var u = new URL(url);
      return u.protocol === "http:" || u.protocol === "https:" ? { href: url, host: u.hostname.replace(/^www\./, "") } : null;
    } catch (e) { return null; }
  }
  function node(field, o, shown) {
    var to = shown && shown !== "–" ? address(field, o) : null;
    if (!to) return document.createTextNode(shown || "–");
    var a = document.createElement("a");
    a.className = "ext"; a.href = to.href; a.target = "_blank"; a.rel = "noopener noreferrer";
    a.title = t("ext.open", { host: to.host }); a.textContent = shown;
    a.onclick = function(e) { e.stopPropagation(); }; // a table row around it must not react
    return a;
  }
  return {
    DEFAULTS: DEFAULTS,
    call: function(o) { return node("call", o, callsign(o)); },
    reg: function(o) { return node("reg", o, text(o.reg)); },
    hex: function(o) { return node("hex", o, text(o.hex).toUpperCase()); }
  };
})();
