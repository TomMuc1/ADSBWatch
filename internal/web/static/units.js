/* Central formatting and conversion of values with units, loaded after i18n.js.
   Inputs are always metric (km, m, km/h, m/s); the system (I18N.units: metric,
   imperial, aviation) is known once I18N.ready has resolved.
   Unit symbols are international and not translated.
   Examples: 3 km = 1.86 mi = 1.62 NM; 2000 m = 6562 ft;
   800 km/h = 497 mph = 432 kt; 5 m/s = 984 ft/min. */
(function() {
  var FT = 0.3048, MI = 1.609344, NM = 1.852, FPM = FT / 60; // size of one unit in the metric base unit
  function u(sym, size, digits) { return { sym: sym, size: size, digits: digits }; }
  var km = u("km", 1, 1), m = u("m", 1, 0), kmh = u("km/h", 1, 0), ms = u("m/s", 1, 1),
    ft = u("ft", FT, 0), fpm = u("ft/min", FPM, 0);
  var SYSTEMS = {
    metric: { dist: km, alt: m, speed: kmh, vrate: ms },
    imperial: { dist: u("mi", MI, 1), alt: ft, speed: u("mph", MI, 0), vrate: fpm },
    aviation: { dist: u("NM", NM, 1), alt: ft, speed: u("kt", NM, 0), vrate: fpm }
  };
  // Input fields: decimals shown after a conversion, and decimals kept in the metric value.
  var INPUT_DIGITS = { dist: 2, alt: 0 }, STORE_DIGITS = { dist: 3, alt: 1 };
  function unit(kind) { return (SYSTEMS[I18N.units] || SYSTEMS.metric)[kind]; }
  function round(v, digits) { var f = Math.pow(10, digits); return Math.round(v * f) / f; }
  function conv(kind, v) { return v / unit(kind).size; }
  // num is the number alone (for table columns with the unit in the header); "–" if missing.
  function num(kind, v, digits) {
    return v == null ? "–" : I18N.num(conv(kind, v), digits == null ? unit(kind).digits : digits);
  }
  function text(kind, v, digits) {
    return v == null ? "–" : num(kind, v, digits) + " " + unit(kind).sym;
  }
  // toInput gives the text of an input field: no grouping, decimal sign of the language.
  // Metric values are shown unchanged.
  function toInput(kind, v) {
    if (v == null) return "";
    if (unit(kind).size !== 1) v = round(conv(kind, v), INPUT_DIGITS[kind]);
    return String(v).replace(".", I18N.num(1.5, 1).charAt(1));
  }
  // An altitude may be typed with thousands separators, as it is shown everywhere: 10.000, 10,000, 10 000.
  var GROUPED = /^[+-]?[1-9]\d{0,2}([.,'’ \u00a0\u202f])\d{3}(?:\1\d{3})*(?:(?!\1)[.,]\d+)?$/;
  // In other numbers one separator with three digits behind it can be meant either way.
  var UNCLEAR = /^[+-]?([1-9]\d{0,2})[.,](\d{3})$/;
  // number parses what was typed (comma or point as the decimal sign), NaN if it is no number.
  function number(s) { return s.trim() === "" ? NaN : Number(s.trim().replace(",", ".")); }
  // unclear explains why a number that is no altitude is refused, "" if it is clear.
  function unclear(s) {
    var m = UNCLEAR.exec(String(s).trim()), rest;
    if (!m) return "";
    rest = m[2].replace(/0+$/, "");
    return t("number.unclear", { value:m[0], whole:m[1] + m[2],
      decimal:m[1] + (rest && I18N.num(1.5, 1).charAt(1) + rest + (rest.length === 3 ? "0" : "")) });
  }
  // fromInput parses a field into the metric value: null if the field is empty, NaN if it is not a number or unclear.
  function fromInput(kind, s) {
    s = String(s).trim();
    if (s === "") return null;
    var g = kind === "alt" && GROUPED.exec(s);
    if (g) s = s.split(g[1]).join("");
    else if (kind !== "alt" && unclear(s)) return NaN;
    var v = number(s), size = unit(kind).size;
    if (!isFinite(v)) return NaN;
    return size === 1 ? v : round(v * size, STORE_DIGITS[kind]);
  }
  window.U = {
    sym: function(kind) { return unit(kind).sym; },
    // size of one displayed unit in the metric base unit (1.609344 for mi)
    size: function(kind) { return unit(kind).size; },
    num: num,
    toInput: toInput,
    fromInput: fromInput,
    number: number,
    unclear: unclear,
    dist: function(v, digits) { return text("dist", v, digits); },
    alt: function(v, digits) { return text("alt", v, digits); },
    speed: function(v, digits) { return text("speed", v, digits); },
    vrate: function(v, digits) { return text("vrate", v, digits); }
  };
})();
