"use strict";
/* Table cells are shortened by number of characters, on all pages (SPEC 9). This is the only
   place that creates a td: Cells.td for a column with a limit, Cells.free for the tables of
   label and value without column headings. Longer than the limit: the first limit−1
   characters and "…", the whole value as tooltip. Only what is shown is shortened. */
var Cells = (function() {
  var MAX = {
    // keys of the columns of the live list
    country: 6, flight: 8, hex: 7, reg: 10, type: 4, operator: 16, altm: 9, alt: 6, fl: 6, vr: 7, gs: 5, gskt: 5,
    dist: 6, brg: 8, track: 4, squawk: 4, rssi: 6, seen: 5, src: 5, cat: 2, einsatz: 18,
    // the other pages
    typefull: 24, squawks: 14, sources: 18, time: 20, last_seen: 28, count: 8, share: 8, details: 8,
    rule: 21, recipients: 30, status: 23, attempt: 3, error: 40, event: 60, level: 13,
    positions: 7, min_height: 7, max_height: 7, min_dist: 7, alarm: 9, day: 31, number: 9
  };
  // type is what is shown as the type of an aircraft everywhere: its code, like A320, else its name; never the ICAO
  // description of the kind of aircraft, like L2J.
  function type(code, desc) { return code || (/^[A-Z][0-9C][A-Z-]$/.test(desc || "") ? "" : desc) || "–"; }
  // fl is a flight level; there is none below zero.
  function fl(level) { return "FL" + String(Math.max(0, level)).padStart(3, "0"); }
  // One character each, a flag (two regional indicators) counts as one.
  function chars(s) { return s.match(/[\u{1F1E6}-\u{1F1FF}]{2}|[\s\S]/gu) || []; }
  function short(text, max) {
    var c = chars(text);
    return c.length > max ? c.slice(0, max - 1).join("") + "…" : text;
  }
  function make(content, cls) {
    var td = document.createElement("td");
    if (cls) td.className = cls;
    if (content != null) td.append(content);
    return td;
  }
  // content is a text or a node holding one text: a link or a badge.
  function td(field, content, cls) {
    var cell = make(content, cls), max = MAX[field];
    if (!max) { console.error("cells.js: unknown field " + field); return cell; }
    var full = cell.textContent, shown = short(full, max);
    if (shown === full) return cell;
    var target = cell.firstElementChild;
    if (target) { // an own tooltip (link target, reasons) stays below the value
      target.textContent = shown;
      target.title = target.title ? full + "\n" + target.title : full;
    } else {
      cell.textContent = shown;
      cell.title = full;
    }
    cell.dataset.full = full;
    return cell;
  }
  // Touch devices have no tooltip: a tap on a shortened cell shows the whole value in a
  // bubble until the next tap or scroll. It hangs on the body, because the live list is
  // rebuilt every second. Clicks on rows and links work as before.
  var bubble = null;
  function close() { if (bubble) { bubble.remove(); bubble = null; } }
  function open(cell) {
    var at = cell.getBoundingClientRect(), edge = 8;
    bubble = document.createElement("div");
    bubble.className = "cellbubble";
    bubble.textContent = cell.dataset.full;
    document.body.appendChild(bubble);
    var w = bubble.offsetWidth, h = bubble.offsetHeight, view = document.documentElement;
    bubble.style.left = Math.max(edge, Math.min(at.left, view.clientWidth - w - edge)) + "px";
    bubble.style.top = (at.bottom + h + edge > view.clientHeight ? at.top - h - 4 : at.bottom + 4) + "px";
  }
  document.addEventListener("pointerdown", close, true);
  document.addEventListener("scroll", close, true);
  // capture: before the row's own handler rebuilds the list, and although links stop the event
  document.addEventListener("click", function(e) {
    close();
    if (!window.matchMedia("(pointer:coarse)").matches || !e.target.closest) return;
    var cell = e.target.closest("td[data-full]");
    if (cell && !e.target.closest("a")) open(cell);
  }, true);
  return { type: type, fl: fl, td: td, free: make, MAX: MAX };
})();
