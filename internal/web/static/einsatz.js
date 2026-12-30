/* Mission ("Einsatz") display helpers shared by the live list, search and detail page.
   Codes: "mil", "mil?", "gov", "gov?" or empty (see internal/einsatz). */
function einsatzLabel(code) {
  var m = { "mil":t("mission.mil"), "mil?":t("mission.mil_maybe"), "gov":t("mission.gov"), "gov?":t("mission.gov_maybe") };
  return m[code] || "";
}
/* Badge element (null when no mission); the reasons appear as tooltip. */
function einsatzNode(code, reason) {
  var label = einsatzLabel(code);
  if (!label) return null;
  var s = document.createElement("span");
  s.className = "ein " + (code.indexOf("mil") === 0 ? "mil" : "gov");
  s.textContent = label;
  if (reason) s.title = einsatzReason(reason);
  return s;
}
/* Reasons are codes joined by ", ", a value after ":" (e.g. "callsign:GAF, hexblock:DE").
   Unknown entries (older texts) are shown unchanged. */
function einsatzReason(reason) {
  if (!reason) return "";
  return reason.split(", ").map(function(r) {
    var i = r.indexOf(":"), code = i < 0 ? r : r.slice(0, i), p = { value: i < 0 ? "" : r.slice(i + 1) };
    switch (code) {
      case "piaware_mil": return t("mission.reason.piaware_mil");
      case "list_mil": return t("mission.reason.list_mil");
      case "registration": return t("mission.reason.registration");
      case "callsign": return t("mission.reason.callsign", p);
      case "operator": return t("mission.reason.operator");
      case "hexblock": return t("mission.reason.hexblock", p);
      case "piaware_interesting": return t("mission.reason.piaware_interesting");
      case "list_interesting": return t("mission.reason.list_interesting");
      case "squawk_0020": return t("mission.reason.squawk_0020");
      case "helicopter": return t("mission.reason.helicopter");
    }
    return r;
  }).join(", ");
}
