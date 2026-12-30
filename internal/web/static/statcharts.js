/* Graphics of the statistics page as SVG, loaded after i18n.js and chart.js;
   colours only from style.css.
   StatCharts.spark(values, bars) is the course below the figure of a tile: a line
   with a shaded area, or thin bars. It stretches to the width of its tile.
   var p = StatCharts.plot(element, "line"|"hist", height); p.set(data);
     "line"  a line with a fading area and the highest value marked
     "hist"  muted bars, the selected one in full colour
     data = {label, name, values, labels, titles, format}
     labels are below the axis (as many as fit), titles head the readout, name and
     format(v) make its text. Without a value above 0 it shows "no data".
   var h = StatCharts.heat(element); h.set(data);
     one square per weekday and hour, the stronger the higher its value
     data = {label, name, values[rows][24], rows, titles(row, column), format, low, high}
   Like the charts of chart.js they are drawn in real pixels and show values under
   the mouse, on tap and with the arrow keys. */
(function() {
  var NS = "http://www.w3.org/2000/svg";

  function el(name, attrs, parent) {
    var e = document.createElementNS(NS, name);
    for (var k in attrs) e.setAttribute(k, attrs[k]);
    if (parent) parent.appendChild(e);
    return e;
  }

  function spark(values, bars) {
    var W = 180, H = 28, n = values.length, slot = W / Math.max(n, 1);
    var max = Math.max.apply(null, values.concat([1]));
    var svg = el("svg", { viewBox: "0 0 " + W + " " + H, preserveAspectRatio: "none", "class": "spark", "aria-hidden": "true", focusable: "false" });
    function x(i) { return Math.round((i + 0.5) * slot * 10) / 10; }
    function y(v) { return Math.round((H - 1 - v / max * (H - 4)) * 10) / 10; }
    if (bars) {
      var width = Math.min(2, slot * 0.6);
      values.forEach(function(v, i) {
        if (v) el("rect", { x: x(i) - width / 2, y: y(v), width: width, height: H - 1 - y(v), "class": "bars" }, svg);
      });
    } else if (n) {
      var line = values.map(function(v, i) { return x(i) + " " + y(v); }).join("L");
      // a single value would be invisible without a length
      if (n === 1) line = "0 " + y(values[0]) + "L" + W + " " + y(values[0]);
      var left = n === 1 ? 0 : x(0), right = n === 1 ? W : x(n - 1);
      el("path", { d: "M" + left + " " + (H - 1) + "L" + line + "L" + right + " " + (H - 1) + "Z", "class": "area" }, svg);
      el("path", { d: "M" + line, "class": "line" }, svg);
    }
    el("line", { x1: 0, x2: W, y1: H - 0.5, y2: H - 0.5, "class": "base" }, svg);
    return svg;
  }

  // every returns how many labels to skip so that they do not touch.
  function every(labels, slot, preferred) {
    var longest = 0;
    labels.forEach(function(s) { longest = Math.max(longest, s.length); });
    var need = Math.ceil((6.2 * longest + 8) / slot);
    for (var i = 0; preferred && i < preferred.length; i++) if (preferred[i] >= need) return preferred[i];
    return Math.max(1, need);
  }

  // ---- drawing area with readout, shared by plot and heat ----
  var views = [], fades = 0;

  function div(cls, parent, text) {
    var e = document.createElement("div");
    if (cls) e.className = cls;
    if (text != null) e.textContent = text;
    if (parent) parent.appendChild(e);
    return e;
  }

  // View calls draw(width) and expects it to set this.geo = {at(x, y) -> index,
  // move(index, key) -> index, mark(index) -> x, title(index), value(index)}.
  function View(root, height, draw) {
    var self = this;
    this.root = root;
    this.height = height;
    this.paint = draw;
    this.data = this.geo = null;
    this.index = -1;
    this.width = 0;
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
    function resized() { if (root.clientWidth !== self.width) self.draw(); }
    if (window.ResizeObserver) new ResizeObserver(resized).observe(root);
    else window.addEventListener("resize", resized);
    views.push(this);
  }

  View.prototype.set = function(data) {
    var shown = this.index;
    this.data = data;
    this.draw();
    if (shown >= 0 && this.geo && shown < this.geo.count) this.show(shown);
  };

  View.prototype.draw = function() {
    var svg = this.svg, W = this.width = this.root.clientWidth, H = this.height;
    this.hide();
    this.note.hidden = true;
    this.geo = null;
    svg.textContent = "";
    svg.setAttribute("width", W);
    svg.setAttribute("height", H);
    this.empty.style.lineHeight = H + "px";
    if (!this.data || !W) { this.empty.hidden = true; return; }
    svg.setAttribute("aria-label", this.data.label);
    this.paint(W, H);
    this.empty.hidden = !!this.geo;
    svg.style.visibility = this.geo ? "" : "hidden";
  };

  View.prototype.show = function(i) {
    var g = this.geo, tip = this.tip;
    if (!g) return;
    this.index = i;
    var px = g.mark(i), title = g.title(i), value = g.value(i);
    tip.textContent = "";
    div("chart-when", tip, title);
    var row = div("chart-row", tip), name = document.createElement("span"), b = document.createElement("b");
    name.textContent = this.data.name;
    b.textContent = value;
    row.appendChild(name);
    row.appendChild(b);
    tip.hidden = false;
    // beside the marked value, on the side with room; never outside the width
    var w = tip.offsetWidth, left = px + 12;
    if (left + w > this.width) left = px - 12 - w;
    tip.style.left = Math.max(0, Math.min(left, this.width - w)) + "px";
    this.spoken = title + ", " + this.data.name + " " + value;
  };

  View.prototype.hide = function() {
    this.index = -1;
    this.tip.hidden = true;
    this.live.textContent = "";
    if (this.geo) this.geo.unmark();
  };

  View.prototype.listen = function() {
    var self = this, svg = this.svg;
    function at(x, y) {
      if (!self.geo) return;
      var box = svg.getBoundingClientRect();
      self.show(self.geo.at(x - box.left, y - box.top));
    }
    if (window.PointerEvent) {
      svg.addEventListener("pointermove", function(e) { at(e.clientX, e.clientY); });
      svg.addEventListener("pointerdown", function(e) { at(e.clientX, e.clientY); });
      svg.addEventListener("pointerleave", function(e) { if (e.pointerType === "mouse") self.hide(); });
      // the finger scrolls the page instead
      svg.addEventListener("pointercancel", function() { self.hide(); });
    } else { // old Safari
      svg.addEventListener("mousemove", function(e) { at(e.clientX, e.clientY); });
      svg.addEventListener("mouseleave", function() { self.hide(); });
      var touch = function(e) { at(e.touches[0].clientX, e.touches[0].clientY); };
      svg.addEventListener("touchstart", touch);
      svg.addEventListener("touchmove", touch);
    }
    svg.addEventListener("focus", function() { if (self.geo && self.index < 0) self.show(0); });
    svg.addEventListener("blur", function() { self.hide(); });
    svg.addEventListener("keydown", function(e) {
      if (!self.geo) return;
      var key = e.key.replace("Arrow", "");
      if (key === "Escape" || key === "Esc") { self.hide(); return; }
      var i = self.geo.move(Math.max(self.index, 0), key);
      if (i == null) return;
      e.preventDefault();
      self.show(i);
      self.live.textContent = self.spoken; // read aloud for keyboard users only
    });
  };

  // A tap or click elsewhere closes the readout.
  document.addEventListener(window.PointerEvent ? "pointerdown" : "touchstart", function(e) {
    views.forEach(function(v) { if (v.index >= 0 && !v.root.contains(e.target)) v.hide(); });
  });

  // ---- values side by side ----
  function plot(root, kind, height) {
    var view = new View(root, height, function(W, H) {
      var data = view.data, svg = view.svg, v = data.values, n = v.length;
      var max = Math.max.apply(null, v.concat([0]));
      if (!(max > 0)) return;
      var cut = Chart.limit(v), end = cut != null ? cut : max;
      var T = cut != null ? Chart.OVER : kind === "line" ? 18 : 8, B = 20, R = 6;
      var ys = Chart.scale(0, kind === "hist" ? Math.max(end, 4) : end, 4);
      var texts = ys.ticks.map(function(x) { return I18N.num(x, ys.digits); });
      var L = 10 + 6.6 * Math.max.apply(null, texts.map(function(s) { return s.length; }).concat([3]));
      var slot = (W - L - R) / n;
      function x(i) { return Math.round((L + (i + 0.5) * slot) * 10) / 10; }
      function y(value) { return Math.round((T + (ys.hi - Math.min(value, ys.hi)) / ys.hi * (H - T - B)) * 10) / 10; }
      ys.ticks.forEach(function(value, i) {
        el("line", { x1: L, x2: W - R, y1: y(value), y2: y(value), "class": "grid" }, svg);
        el("text", { x: L - 5, y: y(value) + 4, "text-anchor": "end" }, svg).textContent = texts[i];
      });
      var step = every(data.labels, slot, kind === "line" ? [3, 6, 12] : null);
      for (var i = 0; i < n; i += step) {
        var half = 3.1 * data.labels[i].length;
        el("text", { x: x(i), y: H - 5, "text-anchor": x(i) + half > W ? "end" : "middle" }, svg).textContent = data.labels[i];
      }
      var columns = [];
      if (kind === "line") {
        var points = v.map(function(value, i) { return [x(i), y(value)]; });
        var id = "stat-fade-" + ++fades;
        var fade = el("linearGradient", { id: id, x1: 0, y1: 0, x2: 0, y2: 1 }, el("defs", {}, svg));
        el("stop", { offset: 0, "class": "fade-top" }, fade);
        el("stop", { offset: 1, "class": "fade-bottom" }, fade);
        var path = points.map(function(p) { return p[0] + " " + p[1]; }).join("L");
        el("path", { d: "M" + x(0) + " " + y(0) + "L" + path + "L" + x(n - 1) + " " + y(0) + "Z", style: "fill:url(#" + id + ")" }, svg);
        el("path", { d: "M" + path, "class": "line main" }, svg);
        var top = v.indexOf(max);
        if (max <= ys.hi) {
          el("circle", { cx: x(top), cy: y(max), r: 3.5, "class": "peak main" }, svg);
          el("text", { x: x(top), y: y(max) - 7, "class": "peak", "text-anchor": "middle" }, svg).textContent = data.format(max);
        }
      } else {
        var width = slot * 0.6, base = y(0);
        v.forEach(function(value, i) {
          if (!value) return;
          var left = x(i) - width / 2, top = y(value), r = Math.min(3, width / 2, base - top);
          columns[i] = el("path", { d: "M" + left + " " + base + "V" + (top + r) + "q0 " + -r + " " + r + " " + -r + "h" + (width - 2 * r) +
            "q" + r + " 0 " + r + " " + r + "V" + base + "Z", "class": "column" }, svg);
        });
      }
      var marks = [];
      v.forEach(function(value, i) {
        if (value > ys.hi) marks.push({ x: x(i), v: value, format: data.format, attrs: { "class": "over main" } });
      });
      Chart.overflow(svg, view.note, marks, T, W);
      var cursor = el("g", { "class": "cursor", visibility: "hidden" }, svg);
      var rule = el("line", { y1: T, y2: H - B }, cursor);
      var dot = el("circle", { r: 3.5, "class": "main" }, cursor);
      // bars show the selection themselves; a field without a value has none
      function highlight(i) {
        columns.forEach(function(c, k) { c.classList.toggle("on", k === i); });
      }
      view.geo = {
        count: n,
        at: function(px) { return Math.max(0, Math.min(n - 1, Math.floor((px - L) / slot))); },
        move: function(i, key) {
          return key === "Left" ? Math.max(0, i - 1) : key === "Right" ? Math.min(n - 1, i + 1)
            : key === "Home" ? 0 : key === "End" ? n - 1 : null;
        },
        mark: function(i) {
          rule.setAttribute("x1", x(i));
          rule.setAttribute("x2", x(i));
          dot.setAttribute("cx", x(i));
          dot.setAttribute("cy", y(v[i]));
          cursor.setAttribute("visibility", kind === "line" ? "visible" : "hidden");
          highlight(i);
          return x(i);
        },
        unmark: function() {
          cursor.setAttribute("visibility", "hidden");
          highlight(-1);
        },
        title: function(i) { return data.titles[i]; },
        value: function(i) { return data.format(v[i]); }
      };
    });
    return view;
  }

  // ---- weekday by hour ----
  // strength is the opacity of a square of the value v, of the highest value max.
  function strength(v, max) { return Math.round((0.07 + 0.93 * v / max) * 100) / 100; }

  function heat(root) {
    var ROW = 21, KEY = 40; // height of a row and of the lines below the squares
    var view = new View(root, 7 * ROW + KEY, function(W, H) {
      var data = view.data, svg = view.svg, rows = data.values.length, max = 0;
      data.values.forEach(function(r) { max = Math.max.apply(null, r.concat([max])); });
      if (!(max > 0)) return;
      var L = 8 + 7 * Math.max.apply(null, data.rows.map(function(s) { return s.length; }));
      var cw = (W - L) / 24, gap = Math.min(2, cw / 6), below = rows * ROW;
      data.values.forEach(function(r, w) {
        el("text", { x: 0, y: w * ROW + 14 }, svg).textContent = data.rows[w];
        r.forEach(function(value, h) {
          el("rect", { x: L + h * cw, y: w * ROW, width: cw - gap, height: ROW - 2, rx: 2, "class": "cell", "fill-opacity": strength(value, max) }, svg);
        });
      });
      var hours = [];
      for (var h = 0; h < 24; h++) hours.push(String(h));
      var step = every(hours, cw, [3, 6, 12]);
      for (h = 0; h < 24; h += step) el("text", { x: L + h * cw + (cw - gap) / 2, y: below + 12, "text-anchor": "middle" }, svg).textContent = hours[h];
      // the key: from weak to strong, centred
      var low = 6.2 * data.low.length + 6, from = Math.max(0, (W - low - 96 - 6.2 * data.high.length - 6) / 2);
      el("text", { x: from, y: below + 32 }, svg).textContent = data.low;
      for (var k = 0; k < 6; k++) el("rect", { x: from + low + k * 16, y: below + 23, width: 14, height: 10, rx: 2, "class": "cell", "fill-opacity": strength(k, 5) }, svg);
      el("text", { x: from + low + 102, y: below + 32 }, svg).textContent = data.high;
      var frame = el("rect", { width: cw - gap, height: ROW - 2, rx: 2, "class": "frame", visibility: "hidden" }, svg);
      view.geo = {
        count: rows * 24,
        at: function(px, py) {
          return Math.max(0, Math.min(rows - 1, Math.floor(py / ROW))) * 24 + Math.max(0, Math.min(23, Math.floor((px - L) / cw)));
        },
        move: function(i, key) {
          var w = Math.floor(i / 24), h = i % 24;
          if (key === "Left") h = Math.max(0, h - 1);
          else if (key === "Right") h = Math.min(23, h + 1);
          else if (key === "Up") w = Math.max(0, w - 1);
          else if (key === "Down") w = Math.min(rows - 1, w + 1);
          else if (key === "Home") h = 0;
          else if (key === "End") h = 23;
          else return null;
          return w * 24 + h;
        },
        mark: function(i) {
          var px = L + (i % 24) * cw;
          frame.setAttribute("x", px);
          frame.setAttribute("y", Math.floor(i / 24) * ROW);
          frame.setAttribute("visibility", "visible");
          return px + cw / 2;
        },
        unmark: function() { frame.setAttribute("visibility", "hidden"); },
        title: function(i) { return data.titles(Math.floor(i / 24), i % 24); },
        value: function(i) { return data.format(data.values[Math.floor(i / 24)][i % 24]); }
      };
    });
    return view;
  }

  window.StatCharts = { spark: spark, plot: plot, heat: heat };
})();
