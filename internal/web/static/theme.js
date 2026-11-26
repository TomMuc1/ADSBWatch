/* Theme handling, loaded synchronously in <head> so there is no flash of the wrong theme.
   adsbw.theme = "dark" (default) | "light"; adsbw.map = "dark" (default) | "light". */
(function() {
  var root = document.documentElement;
  function get(k, d) { try { return localStorage.getItem(k) || d; } catch (e) { return d; } }
  function set(k, v) { try { localStorage.setItem(k, v); } catch (e) {} }
  root.setAttribute("data-theme", get("adsbw.theme", "dark"));
  root.setAttribute("data-map", get("adsbw.map", "dark"));

  window.ADSBTheme = {
    /* Adds a "Karte hell/dunkel" button to a Leaflet map. */
    addMapToggle: function(map, position) {
      var c = L.control({ position: position || "topleft" });
      c.onAdd = function() {
        var b = document.createElement("button");
        b.type = "button";
        function label() { b.textContent = root.getAttribute("data-map") === "dark" ? I18N.t("map.map_light") : I18N.t("map.map_dark"); }
        b.onclick = function(e) {
          e.stopPropagation();
          var n = root.getAttribute("data-map") === "dark" ? "light" : "dark";
          root.setAttribute("data-map", n); set("adsbw.map", n); label();
        };
        label();
        L.DomEvent.disableClickPropagation(b);
        return b;
      };
      c.addTo(map);
    }
  };

  document.addEventListener("DOMContentLoaded", function() {
    var nav = document.querySelector("header.nav, .top");
    if (!nav) return;
    var b = document.createElement("button");
    b.type = "button"; b.id = "themeBtn";
    function label() { var d = root.getAttribute("data-theme") === "dark"; b.textContent = d ? "☀" : "☾"; b.title = d ? I18N.t("nav.theme_light") : I18N.t("nav.theme_dark"); }
    b.onclick = function() {
      var n = root.getAttribute("data-theme") === "dark" ? "light" : "dark";
      root.setAttribute("data-theme", n); set("adsbw.theme", n); label();
    };
    label();
    I18N.ready.then(label);
    nav.appendChild(b);
  });
})();
