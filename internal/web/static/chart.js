/* Line charts over time as SVG, loaded after i18n.js.
   var c = Chart(element, {height, label, zero, series, refLines}); c.set(data);
     height    px, default 160
     label     accessible name of the chart
     zero      the value axis includes 0 (default true)
     unit      appended to the numbers of the value axis, e.g. " %" (default none)
     cover     [from, to]: the value axis includes at least this range
     whole     the values are counts: no ticks between whole numbers (default false)
     series    [{name, color, area, gradient, peak, spread, line, format}]
               area: filled down to the axis; spread: shades minimum to maximum where the
               points are combined; spreadAlways: also at the finest resolution
               (step of 60 s and less); line:false draws the shading only (always);
               gradient: the area fades out towards the bottom; peak: a dot and
               the number at the highest value
               format(v) is the text of a value in the readout
     refLines  [{value, name}] dashed horizontal lines
   data = {t:[ms], step_s, series:[{avg, min, max}]}, one entry per option series (or null).
   data.marks = [{t:ms, text}] are vertical lines; their texts are in the readout of the
   steps near them.
   With data.month the steps are calendar months and named like that in the readout.
   Missing values (null) are gaps. c.options may be changed before set().
   Chart.legend(element, items) lists {name, color, kind:"line"|"area"|"dash"}.
   Chart.when(ms, step_s, month) names a step; Chart.scale(lo, hi, n) returns
   round bounds and ticks of a value axis.
   Single spikes do not squash the rest: with Chart.limit(values) the axis ends
   early, the values above are cut off at the top and marked by Chart.overflow; a
   sentence below the chart says so. A value between two gaps is a dot.
   c.top is the upper end of the value axis as drawn.
   It is drawn in real pixels and again when its width changes, so text keeps its size.
   Values are shown under the mouse, on tap and with the arrow keys. */
(function() {
  var NS = "http://www.w3.org/2000/svg";
  var MIN = 60000, HOUR = 60 * MIN, DAY = 24 * HOUR;
  var charts = [], gradients = 0;

  function el(name, attrs, parent, text) {
    var e = document.createElementNS(NS, name);
    for (var k in attrs) e.setAttribute(k, attrs[k]);
    if (text != null) e.textContent = text;
    if (parent) parent.appendChild(e);
    return e;
  }
  function div(cls, parent, text) {
    var e = document.createElement("div");
    if (cls) e.className = cls;
    if (text != null) e.textContent = text;
    if (parent) parent.appendChild(e);
    return e;
  }
  function has(v) { return v != null && isFinite(v); }

  // ---- value axis ----
  // scale returns round bounds and ticks covering lo..hi in about n intervals.
  function scale(lo, hi, n) {
    if (hi - lo <= 0) {
      var pad = Math.abs(hi) * 0.1 || 1;
      hi += pad;
      if (lo !== 0) lo -= pad;
    }
    var raw = (hi - lo) / n, mag = Math.pow(10, Math.floor(Math.log(raw) / Math.LN10)), f = raw / mag;
    var step = (f <= 1 ? 1 : f <= 2 ? 2 : f <= 2.5 ? 2.5 : f <= 5 ? 5 : 10) * mag;
    var a = Math.floor(lo / step + 1e-9), b = Math.ceil(hi / step - 1e-9), ticks = [];
    for (var i = a; i <= b; i++) ticks.push(i * step);
    var digits = 0;
    while (digits < 6 && Math.abs(step * Math.pow(10, digits) - Math.round(step * Math.pow(10, digits))) > 1e-6) digits++;
    return { lo: a * step, hi: b * step, ticks: ticks, digits: digits };
  }

  // limit returns where the value axis should end if few values are far above the
  // others (SPEC 9): with at least 10 values and the highest more than three times
  // their 95 % value p (nearest rank), at p and 15 % more. Otherwise null.
  function limit(values) {
    var v = values.filter(has).sort(function(a, b) { return a - b; }), n = v.length;
    if (n < 10) return null;
    var p = v[Math.ceil(n * 95 / 100) - 1];
    return p > 0 && v[n - 1] > 3 * p ? p * 1.15 : null;
  }
  var NEAR = 6; // pixels between a step and a mark that count as the same place
  var OVER = 24; // room above the axis for overflow
  // overflow marks the values above the axis with a triangle above its upper end
  // (at top), the highest one with its number above the triangles, and shows the note about them.
  // marks = [{x, v, format, attrs}].
  function overflow(svg, note, marks, top, right) {
    var high = null;
    note.hidden = !marks.length;
    marks.forEach(function(m) {
      var attrs = { d: "M" + m.x + " " + (top - 9) + "l4.5 7h-9z" };
      for (var k in m.attrs) attrs[k] = m.attrs[k];
      el("path", attrs, svg);
      if (!high || m.v > high.v) high = m;
    });
    if (!high) return;
    var text = high.format(high.v), half = 3.5 * text.length;
    el("text", { x: high.x, y: top - 12, "class": "peak",
      "text-anchor": high.x + half > right ? "end" : high.x - half < 0 ? "start" : "middle" }, svg, text);
  }

  // ---- time axis, in the configured time zone (I18N.tz) ----
  var wallFmt;
  // wall returns the clock reading of the zone at ms, as if it were UTC.
  function wall(ms) {
    wallFmt = wallFmt || new Intl.DateTimeFormat("en-US", { timeZone: I18N.tz, hour12: false, year: "numeric", month: "numeric",
      day: "numeric", hour: "numeric", minute: "numeric" });
    var p = {};
    wallFmt.formatToParts(new Date(ms)).forEach(function(x) { p[x.type] = +x.value; });
    return Date.UTC(p.year, p.month - 1, p.day, p.hour % 24, p.minute);
  }
  // fromWall is the reverse for midnights. Where the clocks change at midnight, a
  // label may be an hour off on that day.
  function fromWall(w) {
    var guess = w - (wall(w) - w);
    return w - (wall(guess) - guess);
  }
  var formats = {};
  function stamp(ms, id, opts) {
    var f = formats[id];
    if (!f) { opts.timeZone = I18N.tz; f = formats[id] = new Intl.DateTimeFormat(I18N.locale, opts); }
    return f.format(new Date(ms));
  }
  var CLOCK = [10, 15, 30, 60, 120, 180, 240, 360, 720], DAYS = [1, 2, 5, 7, 14], MONTHS = [1, 2, 3, 6, 12, 24, 60, 120];
  // timeTicks returns at most max round times between from and to, with their labels.
  function timeTicks(from, to, max) {
    var span = to - from, i, out = [];
    max = Math.max(max, 2);
    // above two days clock times alone would not tell the days apart
    for (i = 0; span <= 2 * DAY && i < CLOCK.length; i++) {
      var every = CLOCK[i];
      if (span / (every * MIN) > max) continue;
      // All zones are a multiple of 5 minutes off UTC, also the half hour ones, so these
      // steps hit every round clock time.
      for (var ms = Math.ceil(from / (5 * MIN)) * 5 * MIN; ms <= to; ms += 5 * MIN) {
        var w = wall(ms);
        if (Math.round(w % DAY / MIN) % every === 0) out.push({ t: ms, text: I18N.hourMinute(ms) });
      }
      return out;
    }
    var first = Math.floor(wall(from) / DAY) * DAY, last = wall(to);
    for (i = 0; i < DAYS.length; i++) {
      var days = DAYS[i];
      if (span / (days * DAY) > max) continue;
      for (var d = first; d <= last; d += DAY) {
        // counted from a Monday, so that weeks start on Mondays
        if ((d / DAY + 3) % days !== 0) continue;
        var at = fromWall(d);
        if (at >= from && at <= to) out.push({ t: at, text: stamp(at, "dayMonth", { day: "2-digit", month: "2-digit" }) });
      }
      return out;
    }
    var months = MONTHS[MONTHS.length - 1];
    for (i = 0; i < MONTHS.length; i++) {
      if (span / (MONTHS[i] * 30.4 * DAY) <= max) { months = MONTHS[i]; break; }
    }
    var start = new Date(first);
    for (var m = start.getUTCFullYear() * 12 + start.getUTCMonth(); ; m++) {
      var utc = Date.UTC(Math.floor(m / 12), m % 12, 1);
      if (utc > last) break;
      if (m % months !== 0) continue;
      var t = fromWall(utc);
      if (t < from || t > to) continue;
      out.push({ t: t, text: months >= 12 ? stamp(t, "year", { year: "numeric" })
        : m % 12 === 0 ? stamp(t, "monthYear", { month: "short", year: "numeric" }) : stamp(t, "month", { month: "short" }) });
    }
    return out;
  }
  // when is the heading of the readout.
  function when(ms, step, month) {
    if (month) return stamp(ms, "monthOf", { month: "long", year: "numeric" });
    if (step >= 7 * 86400) return I18N.date(ms) + " – " + I18N.date(ms + 6 * DAY + 12 * HOUR);
    if (step >= 86400) return I18N.date(ms);
    return I18N.date(ms) + " " + I18N.hourMinute(ms);
  }

  // ---- shapes ----
  // runs calls fn(first, last) for every stretch of indices for which ok(i) holds.
  function runs(n, ok, fn) {
    var from = -1;
    for (var i = 0; i <= n; i++) {
      if (i < n && ok(i)) { if (from < 0) from = i; }
      else if (from >= 0) { fn(from, i - 1); from = -1; }
    }
  }
  function linePath(n, xs, y, v) {
    var d = "";
    runs(n, function(i) { return has(v[i]); }, function(a, b) {
      if (a === b) return; // a dot, see draw
      d += "M" + xs[a] + " " + y(v[a]);
      for (var i = a + 1; i <= b; i++) d += "L" + xs[i] + " " + y(v[i]);
    });
    return d;
  }
  // bandPath is the area between top[i] and bottom(i).
  function bandPath(n, xs, y, top, bottom) {
    var d = "";
    runs(n, function(i) { return has(top[i]) && has(bottom(i)); }, function(a, b) {
      var w = a === b ? 0.5 : 0, i;
      d += "M" + (xs[a] - w) + " " + y(top[a]);
      for (i = a + 1; i <= b; i++) d += "L" + xs[i] + " " + y(top[i]);
      if (w) d += "h" + 2 * w + "V" + y(bottom(a)) + "h" + -2 * w;
      else for (i = b; i >= a; i--) d += "L" + xs[i] + " " + y(bottom(i));
      d += "Z";
    });
    return d;
  }

  function Chart(root, options) {
    if (!(this instanceof Chart)) return new Chart(root, options);
    var self = this;
    this.root = root;
    this.options = options;
    this.data = null;
    this.top = null;
    this.index = -1; // point shown in the readout
    root.classList.add("chart");
    root.textContent = "";
    this.svg = el("svg", { tabindex: "0", role: "img", focusable: "true" }, root);
    this.empty = div("chart-empty", root, t("chart.no_data"));
    this.tip = div("chart-tip", root);
    this.note = div("chart-note", root, t("chart.overflow"));
    this.live = div("chart-live", root);
    this.live.setAttribute("aria-live", "polite");
    this.tip.hidden = this.empty.hidden = this.note.hidden = true;
    this.listen();
    this.width = 0;
    if (window.ResizeObserver) new ResizeObserver(function() { self.resized(); }).observe(root);
    else window.addEventListener("resize", function() { self.resized(); });
    charts.push(this);
  }

  Chart.prototype.set = function(data) {
    // keep the readout on the same time across updates
    var shown = this.index >= 0 && this.data ? this.data.t[this.index] : null;
    this.data = data;
    this.draw();
    if (shown != null && this.geo) {
      var i = data.t.indexOf(shown);
      if (i >= 0) this.show(i); else this.hide();
    }
  };

  Chart.prototype.resized = function() {
    if (this.root.clientWidth === this.width) return;
    this.hide();
    this.draw();
  };

  Chart.prototype.draw = function() {
    var o = this.options, data = this.data, svg = this.svg;
    var W = this.width = this.root.clientWidth, H = o.height || 160;
    svg.textContent = "";
    this.geo = null;
    this.top = null;
    this.tip.hidden = this.note.hidden = true;
    svg.setAttribute("width", W);
    svg.setAttribute("height", H);
    svg.setAttribute("aria-label", o.label || "");
    this.empty.style.lineHeight = H + "px";
    if (!data || !W) { this.empty.hidden = true; return; }

    var n = data.t.length, lo = Infinity, hi = -Infinity, found = false;
    var series = o.series.map(function(s, k) {
      var v = data.series[k] || {};
      var band = s.line === false || (s.spread && (s.spreadAlways || data.step_s > 60));
      return { opt: s, avg: v.avg || [], min: v.min || [], max: v.max || [], band: !!(band && v.min && v.max) };
    });
    function take(v) { if (has(v)) { if (v < lo) lo = v; if (v > hi) hi = v; } }
    series.forEach(function(s) {
      for (var i = 0; i < n; i++) {
        if (s.opt.line !== false) { take(s.avg[i]); if (has(s.avg[i])) found = true; }
        if (s.band) { take(s.min[i]); take(s.max[i]); }
      }
    });
    this.empty.hidden = found;
    this.svg.style.visibility = found ? "" : "hidden";
    if (!found) return;
    // the upper value of a series at i: the top of its shading, else its line
    function upper(s, i) { return s.band ? s.max[i] : s.opt.line !== false ? s.avg[i] : null; }
    var uppers = [];
    series.forEach(function(s) {
      for (var i = 0; i < n; i++) uppers.push(upper(s, i));
    });
    var cut = limit(uppers);
    if (cut != null) hi = Math.max(cut, lo);
    (o.refLines || []).forEach(function(r) { if (cut == null || r.value <= cut) take(r.value); });
    if (o.zero !== false) { take(0); }
    if (o.cover) o.cover.forEach(take);

    var T = cut != null ? OVER : series.some(function(s) { return s.opt.peak; }) ? 18 : 8, B = 20, R = 10;
    var count = H < 120 ? 2 : 4;
    // counts up to the number of intervals get one tick per whole number
    var ys = o.whole && hi - lo < count ? scale(lo, Math.max(hi, lo + 1), Math.max(1, Math.ceil(hi - lo))) : scale(lo, hi, count);
    var labels = ys.ticks.map(function(v) { return I18N.num(v, ys.digits) + (o.unit || ""); });
    // at least as wide as five characters, so that charts above each other share their time axis
    var L = 10 + 6.6 * Math.max.apply(null, labels.map(function(s) { return s.length; }).concat([5]));
    var from = data.t[0], to = data.t[n - 1];
    if (to <= from) to = from + data.step_s * 1000;
    function r1(v) { return Math.round(v * 10) / 10; }
    function x(ms) { return r1(L + (ms - from) / (to - from) * (W - L - R)); }
    function y(v) { return r1(T + (ys.hi - Math.min(v, ys.hi)) / (ys.hi - ys.lo) * (H - T - B)); }
    this.top = ys.hi;
    var xs = data.t.map(x);

    ys.ticks.forEach(function(v, i) {
      el("line", { x1: L, x2: W - R, y1: y(v), y2: y(v), "class": "grid" }, svg);
      el("text", { x: L - 5, y: y(v) + 4, "text-anchor": "end" }, svg, labels[i]);
    });
    timeTicks(from, to, Math.floor((W - L - R) / 64)).forEach(function(k) {
      var px = x(k.t), half = 3.3 * k.text.length;
      // labels at the edges move inwards instead of being cut off
      var anchor = px - half < 0 ? "start" : px + half > W ? "end" : "middle";
      el("text", { x: px, y: H - 5, "text-anchor": anchor }, svg, k.text);
    });

    // all shading below all lines
    series.forEach(function(s) {
      if (s.opt.area) {
        var base = Math.max(ys.lo, Math.min(0, ys.hi));
        var shape = { d: bandPath(n, xs, y, s.avg, function(i) { return has(s.avg[i]) ? base : null; }), "class": "fill", style: "fill:" + s.opt.color };
        if (s.opt.gradient) {
          var id = "chart-fade-" + ++gradients;
          var fade = el("linearGradient", { id: id, x1: 0, y1: 0, x2: 0, y2: 1 }, el("defs", {}, svg));
          el("stop", { offset: 0, style: "stop-color:" + s.opt.color + ";stop-opacity:.32" }, fade);
          el("stop", { offset: 1, style: "stop-color:" + s.opt.color + ";stop-opacity:.02" }, fade);
          shape = { d: shape.d, style: "fill:url(#" + id + ")" };
        }
        el("path", shape, svg);
      }
      if (s.band) el("path", { d: bandPath(n, xs, y, s.max, function(i) { return s.min[i]; }), "class": "band", style: "fill:" + s.opt.color }, svg);
    });
    (o.refLines || []).forEach(function(r) {
      if (has(r.value) && r.value <= ys.hi) el("line", { x1: L, x2: W - R, y1: y(r.value), y2: y(r.value), "class": "ref" }, svg);
    });
    series.forEach(function(s) {
      if (s.opt.line === false) return;
      el("path", { d: linePath(n, xs, y, s.avg), "class": "line", style: "stroke:" + s.opt.color }, svg);
      runs(n, function(i) { return has(s.avg[i]); }, function(a, b) {
        if (a === b && s.avg[a] <= ys.hi) el("circle", { cx: xs[a], cy: y(s.avg[a]), r: 2, "class": "single", style: "fill:" + s.opt.color }, svg);
      });
    });
    series.forEach(function(s) {
      if (!s.opt.peak) return;
      var at = -1;
      for (var i = 0; i < n; i++) if (has(s.avg[i]) && (at < 0 || s.avg[i] >= s.avg[at])) at = i;
      if (at < 0 || s.avg[at] <= 0 || s.avg[at] > ys.hi) return;
      var text = (s.opt.format || I18N.short)(s.avg[at]), half = 3.5 * text.length;
      el("circle", { cx: xs[at], cy: y(s.avg[at]), r: 3.5, "class": "peak", style: "fill:" + s.opt.color }, svg);
      el("text", { x: xs[at], y: y(s.avg[at]) - 7, "class": "peak",
        "text-anchor": xs[at] + half > W ? "end" : xs[at] - half < L ? "start" : "middle" }, svg, text);
    });

    var marks = [];
    xs.forEach(function(px, i) {
      var mark = null;
      series.forEach(function(s) {
        var v = upper(s, i);
        if (has(v) && v > ys.hi && (!mark || v > mark.v))
          mark = { x: px, v: v, format: s.opt.format || I18N.short, attrs: { "class": "over", style: "fill:" + s.opt.color } };
      });
      if (mark) marks.push(mark);
    });
    overflow(svg, this.note, marks, T, W);

    // marks: a line over the whole height with a triangle at its top. The last step goes on after its start.
    var flags = [];
    (data.marks || []).forEach(function(m) {
      if (m.t < from || m.t >= Math.max(to, data.t[n - 1] + data.step_s * 1000)) return;
      var px = x(Math.min(m.t, to));
      el("path", { d: "M" + px + " " + T + "V" + (H - B), "class": "mark" }, svg);
      el("path", { d: "M" + (px - 4) + " " + T + "h8l-4 6z", "class": "markhead" }, svg);
      flags.push({ x: px, t: m.t, text: m.text });
    });

    var cursor = el("g", { "class": "cursor", visibility: "hidden" }, svg);
    var rule = el("line", { y1: T, y2: H - B }, cursor);
    var dots = series.map(function(s) { return el("circle", { r: 3.5, style: "fill:" + s.opt.color }, cursor); });
    this.geo = { xs: xs, y: y, series: series, cursor: cursor, rule: rule, dots: dots, marks: flags };
  };

  Chart.prototype.filled = function(i) {
    return this.geo.series.some(function(s) { return has(s.avg[i]) || (s.band && has(s.max[i])); });
  };

  Chart.prototype.show = function(i) {
    var g = this.geo, data = this.data;
    if (!g || i < 0 || i >= data.t.length) return;
    this.index = i;
    var px = g.xs[i], tip = this.tip, spoken = [when(data.t[i], data.step_s, data.month)], any = false;
    tip.textContent = "";
    div("chart-when", tip, spoken[0]);
    g.series.forEach(function(s, k) {
      var line = s.opt.line !== false, v = s.avg[i];
      var dot = g.dots[k];
      dot.setAttribute("visibility", line && has(v) ? "inherit" : "hidden");
      if (line && has(v)) { dot.setAttribute("cx", px); dot.setAttribute("cy", g.y(v)); }
      var fmt = s.opt.format || function(x) { return I18N.short(x); };
      var range = s.band && has(s.min[i]) && has(s.max[i]) ? fmt(s.min[i]) + " – " + fmt(s.max[i]) : "";
      var text = line && has(v) ? fmt(v) : "";
      if (!text && !range) return;
      any = true;
      var row = div("chart-row", tip), key = document.createElement("i");
      key.className = line ? "" : "area";
      key.style.background = s.opt.color;
      row.appendChild(key);
      var name = document.createElement("span"); name.textContent = s.opt.name; row.appendChild(name);
      var b = document.createElement("b"); b.textContent = text || range; row.appendChild(b);
      if (text && range) div("chart-range", tip, range);
      spoken.push(s.opt.name + " " + (text || range));
    });
    if (!any) { div("chart-range", tip, t("chart.no_data")); spoken.push(t("chart.no_data")); }
    // the marks nearest to this step, and those a finger cannot tell from it
    var before = i > 0 ? (px - g.xs[i - 1]) / 2 : 0, after = i < g.xs.length - 1 ? (g.xs[i + 1] - px) / 2 : 0;
    g.marks.forEach(function(m) {
      if (m.x < px - Math.max(before, NEAR) || m.x > px + Math.max(after, NEAR)) return;
      div("chart-mark", tip, when(m.t, 0) + " · " + m.text);
      spoken.push(m.text);
    });
    g.rule.setAttribute("x1", px); g.rule.setAttribute("x2", px);
    g.cursor.setAttribute("visibility", "visible");
    tip.hidden = false;
    // beside the crosshair, on the side with room; never outside the chart's width
    var w = tip.offsetWidth, left = px + 12;
    if (left + w > this.width) left = px - 12 - w;
    tip.style.left = Math.max(0, Math.min(left, this.width - w)) + "px";
    this.spoken = spoken.join(", ");
  };

  Chart.prototype.hide = function() {
    this.index = -1;
    this.tip.hidden = true;
    this.live.textContent = "";
    if (this.geo) this.geo.cursor.setAttribute("visibility", "hidden");
  };

  // nearest is the index of the point closest to the position clientX.
  Chart.prototype.nearest = function(clientX) {
    var xs = this.geo.xs, px = clientX - this.svg.getBoundingClientRect().left, a = 0, b = xs.length - 1;
    while (b - a > 1) { var m = (a + b) >> 1; if (xs[m] < px) a = m; else b = m; }
    return px - xs[a] <= xs[b] - px ? a : b;
  };

  Chart.prototype.listen = function() {
    var self = this, svg = this.svg;
    function at(x) { if (self.geo) self.show(self.nearest(x)); }
    if (window.PointerEvent) {
      svg.addEventListener("pointermove", function(e) { at(e.clientX); });
      svg.addEventListener("pointerdown", function(e) { at(e.clientX); });
      svg.addEventListener("pointerleave", function(e) { if (e.pointerType === "mouse") self.hide(); });
      // the finger scrolls the page instead
      svg.addEventListener("pointercancel", function() { self.hide(); });
    } else { // old Safari
      svg.addEventListener("mousemove", function(e) { at(e.clientX); });
      svg.addEventListener("mouseleave", function() { self.hide(); });
      var touch = function(e) { at(e.touches[0].clientX); };
      svg.addEventListener("touchstart", touch);
      svg.addEventListener("touchmove", touch);
    }
    svg.addEventListener("focus", function() {
      if (!self.geo || self.index >= 0) return;
      for (var i = self.data.t.length - 1; i >= 0; i--) if (self.filled(i)) { self.show(i); return; }
    });
    svg.addEventListener("blur", function() { self.hide(); });
    svg.addEventListener("keydown", function(e) {
      if (!self.geo) return;
      var last = self.data.t.length - 1, i = self.index < 0 ? last : self.index, k = e.key;
      if (k === "ArrowLeft" || k === "Left") i = Math.max(0, i - 1);
      else if (k === "ArrowRight" || k === "Right") i = Math.min(last, i + 1);
      else if (k === "Home") i = 0;
      else if (k === "End") i = last;
      else if (k === "Escape" || k === "Esc") { self.hide(); return; }
      else return;
      e.preventDefault();
      self.show(i);
      self.live.textContent = self.spoken; // read aloud for keyboard users only
    });
  };

  // A tap or click elsewhere closes the readout.
  document.addEventListener(window.PointerEvent ? "pointerdown" : "touchstart", function(e) {
    charts.forEach(function(c) { if (c.index >= 0 && !c.root.contains(e.target)) c.hide(); });
  });

  Chart.legend = function(root, items) {
    root.classList.add("chart-legend");
    root.textContent = "";
    items.forEach(function(item) {
      var s = document.createElement("span"), key = document.createElement("i");
      key.className = item.kind === "area" || item.kind === "dash" ? item.kind : "";
      if (item.kind === "dash") key.style.borderColor = item.color || "var(--mut)";
      else key.style.background = item.color;
      s.appendChild(key);
      s.appendChild(document.createTextNode(item.name));
      root.appendChild(s);
    });
  };

  Chart.when = when;
  Chart.scale = scale;
  Chart.limit = limit;
  Chart.overflow = overflow;
  Chart.OVER = OVER;
  window.Chart = Chart;
})();
