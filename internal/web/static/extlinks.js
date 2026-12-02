"use strict";
/* Links from callsign, registration and hex code to external services. Nothing is loaded from
   them; only a click sends anything there. Without a real value the result is a plain text node. */
var ExtLink = (function() {
  function plain(text) { return document.createTextNode(text || "–"); }
  function link(url, title, text) {
    var a = document.createElement("a");
    a.className = "ext"; a.href = url; a.target = "_blank"; a.rel = "noopener noreferrer";
    a.title = t(title); a.textContent = text;
    a.onclick = function(e) { e.stopPropagation(); }; // a table row around it must not react
    return a;
  }
  // A leading "~" marks an address that is not a real ICAO address: nothing to look up.
  function real(hex) { return !!hex && String(hex).charAt(0) !== "~"; }
  return {
    reg: function(hex, text) {
      if (!text || text === "–" || !real(hex)) return plain(text);
      return link("https://www.planespotters.net/hex/" + encodeURIComponent(String(hex).toUpperCase()), "ext.planespotters", text);
    },
    call: function(callsign) {
      var c = String(callsign || "").trim();
      if (!c || c === "–") return plain();
      return link("https://flightaware.com/live/flight/" + encodeURIComponent(c.toUpperCase()), "ext.flightaware", c);
    },
    hex: function(hex) {
      if (!real(hex)) return plain(hex ? String(hex).toUpperCase() : "");
      return link("https://globe.adsbexchange.com/?icao=" + encodeURIComponent(String(hex).toLowerCase()), "ext.adsbx", String(hex).toUpperCase());
    }
  };
})();
