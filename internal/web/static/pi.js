/* The card "This Raspberry Pi" on the status page, loaded after i18n.js and chart.js.
   var card = PiCard(); card.update(pi) with the field "pi" of /api/system (or undefined).
   Each tile shows the value of now and the course of the last 24 hours. The large
   chart below shows the selected tile, at first the CPU, which has a small chart per
   core below it if there is more than one. Without "pi" (not on Linux)
   the card stays hidden. Below the chart the profile of the computer ("info") in two
   columns, the power supply last on the right. */
(function() {
  "use strict";
  var NS = "http://www.w3.org/2000/svg";
  var RANGES = ["1h", "6h", "24h", "7d", "30d", "90d", "1y", "max"], STORE = "adsbw.pirange";
  var KB = 1024, MB = KB * KB, GB = MB * KB;
  var SPARK_KEYS = "sys_cpu,sys_temp,sys_mem,net_rx,disk_w";
  var CORE_KEYS = ["sys_cpu0", "sys_cpu1", "sys_cpu2", "sys_cpu3"]; // only with more than one core

  function PiCard() {
    function $(id) { return document.getElementById(id); }
    function make(tag, cls, parent, text) {
      var e = document.createElement(tag);
      if (cls) e.className = cls;
      if (text != null) e.textContent = text;
      if (parent) parent.appendChild(e);
      return e;
    }
    function has(v) { return v != null && isFinite(v); }
    function rate(v) {
      if (!has(v)) return "–";
      if (v >= MB) return I18N.num(v / MB, 1) + "\u00a0MB/s";
      return I18N.num(v / KB, 0) + "\u00a0KB/s";
    }
    function percent(v) { return has(v) ? I18N.num(v, 0) + " %" : "–"; }
    function degrees(v) { return has(v) ? I18N.num(v, 1) + " °C" : "–"; }
    function dbm(v) { return has(v) ? I18N.num(v, 0).replace(/^-/, "\u2212") + " dBm" : "–"; }
    function with_(unit) { return function(v) { return I18N.short(v) + " " + unit; }; }
    function line(name, short, n, format, extra) {
      var s = { name: name, short: short, color: "var(--c" + n + ")", format: format, spread: true, spreadAlways: true };
      for (var k in extra || {}) s[k] = extra[k];
      return s;
    }

    // The tiles: spark is the key of the small curve; floor is 0 unless the curve
    // would be a flat line then; charts are those of the large view.
    var TILES = [
      { id: "cpu", spark: "sys_cpu", floor: 0, cores: true, charts: [
        { keys: ["sys_cpu"], series: [line(t("status.pi.cpu"), "", 1, percent, { area: true })] }] },
      { id: "temp", spark: "sys_temp", floor: null, charts: [
        { keys: ["sys_temp"], zero: false, series: [line(t("status.pi.temp"), "", 1, degrees, { area: true })] }] },
      { id: "mem", spark: "sys_mem", floor: 0, top: 100, charts: [
        { keys: ["sys_mem"], series: [line(t("status.pi.series.used"), t("status.pi.line.used"), 1, percent, { area: true })] },
        { keys: ["sys_swap"], factor: 1 / MB, height: 100, series: [line(t("status.pi.series.swap"), t("status.pi.line.swap"), 2, with_("MB"))] }] },
      { id: "net", spark: "net_rx", floor: 0, charts: [
        { keys: ["net_rx", "net_tx"], factor: 1 / KB, series: [
          line(t("status.pi.series.rx"), t("status.pi.line.rx"), 1, with_("KB/s")),
          line(t("status.pi.series.tx"), t("status.pi.line.tx"), 2, with_("KB/s"))] },
        // only while a WLAN is connected and there are values in the period
        { keys: ["wlan"], zero: false, height: 100, show: function(data) { return has(values.wlan_dbm) && summary(data.series.wlan); },
          series: [line(t("status.pi.series.wlan"), t("status.pi.line.wlan"), 3, dbm)] }] },
      { id: "disk", spark: "disk_w", floor: 0, charts: [
        { keys: ["disk_w", "disk_r"], factor: 1 / KB, series: [
          line(t("status.pi.series.written"), t("status.pi.line.written"), 1, with_("KB/s")),
          line(t("status.pi.series.read"), t("status.pi.line.read"), 2, with_("KB/s"))] }] }
    ];

    var open = null, range = "24h", values = null, history = null, sd = true;
    var request = 0, sparkLoaded = 0, bigLoaded = 0, shown = false;
    function stored() {
      try { if (RANGES.indexOf(localStorage.getItem(STORE)) >= 0) range = localStorage.getItem(STORE); } catch (e) {}
    }

    function title(tile) { return t("status.pi." + (tile.id === "disk" ? (sd ? "card" : "disk") : tile.id)); }

    TILES.forEach(function(tile) {
      var b = make("button", "tile", $("pi-tiles"));
      b.type = "button";
      b.setAttribute("aria-pressed", "false");
      b.setAttribute("aria-controls", "pi-big");
      tile.button = b;
      var head = make("span", "head", b);
      tile.name = make("span", "name", head);
      make("span", "period", head, t("status.pi.period"));
      tile.value = make("span", "value", b);
      tile.sub = make("span", "subline", b);
      tile.svg = document.createElementNS(NS, "svg");
      tile.svg.setAttribute("viewBox", "0 0 100 40");
      tile.svg.setAttribute("preserveAspectRatio", "none");
      tile.svg.setAttribute("aria-hidden", "true");
      b.appendChild(tile.svg);
      b.onclick = function() { select(tile); };
    });

    // ---- tiles ----
    function highest(key) {
      var out = null;
      if (history && history.series[key]) history.series[key].max.forEach(function(v) { if (has(v) && (out == null || v > out)) out = v; });
      return out;
    }
    function texts() {
      var p = values;
      var hot = highest("sys_temp");
      if (has(p.temp_c) && (hot == null || p.temp_c > hot)) hot = p.temp_c;
      var mem = "";
      if (has(p.mem_used_bytes) && has(p.mem_total_bytes)) {
        var m = { used: I18N.num(p.mem_used_bytes / GB, 1), total: I18N.num(p.mem_total_bytes / GB, 1) };
        if (has(p.swap_bytes)) { m.swap = I18N.num(p.swap_bytes / MB, 0); mem = t("status.pi.mem_sub_swap", m); }
        else mem = t("status.pi.mem_sub", m);
      }
      return {
        cpu: [percent(p.cpu_pct), t("status.pi.cpu_sub")],
        temp: [degrees(p.temp_c), hot == null ? "" : t("status.pi.temp_sub", { value: degrees(hot) })],
        mem: [percent(p.mem_pct), mem],
        net: [rate(p.net_rx), t("status.pi.net_sub", { value: rate(p.net_tx) }) +
          (has(p.wlan_dbm) ? "\n" + t("status.pi.net_wlan", { value: dbm(p.wlan_dbm) }) : "")],
        disk: [rate(p.disk_w), t("status.pi.disk_sub", { value: rate(p.disk_r) })]
      };
    }
    function renderTiles() {
      var x = texts();
      TILES.forEach(function(tile) {
        tile.name.textContent = title(tile);
        tile.value.textContent = x[tile.id][0];
        tile.sub.textContent = x[tile.id][1];
      });
      if (open) $("pi-title").textContent = title(open);
    }
    function path(d, cls, svg) {
      var e = document.createElementNS(NS, "path");
      e.setAttribute("d", d);
      e.setAttribute("class", cls);
      svg.appendChild(e);
    }
    // spark draws the small curve; missing values stay gaps.
    function spark(tile) {
      var v = (history && history.series[tile.spark] || {}).avg || [], n = v.length;
      tile.svg.textContent = "";
      var seen = v.filter(has);
      if (!seen.length) return;
      var lo = Math.min.apply(null, seen), hi = Math.max.apply(null, seen);
      if (tile.floor != null) lo = tile.floor;
      else { var pad = Math.max((hi - lo) * 0.25, 1); lo -= pad; }
      if (tile.top != null) hi = tile.top;
      if (hi <= lo) hi = lo + 1;
      function x(i) { return Math.round(i / Math.max(n - 1, 1) * 1000) / 10; }
      function y(val) { return Math.round((2 + (hi - val) / (hi - lo) * 36) * 10) / 10; }
      var lines = "", areas = "", from = -1;
      for (var i = 0; i <= n; i++) {
        if (i < n && has(v[i])) { if (from < 0) from = i; continue; }
        if (from < 0) continue;
        var d = "M" + x(from) + " " + y(v[from]);
        for (var j = from + 1; j < i; j++) d += "L" + x(j) + " " + y(v[j]);
        if (i - from === 1) d += "h0.2";
        lines += d;
        areas += d + "L" + x(i - 1) + " 40L" + x(from) + " 40Z";
        from = -1;
      }
      path(areas, "fill", tile.svg);
      path(lines, "line", tile.svg);
    }

    // ---- profile ----
    function dur(s) {
      var d = Math.floor(s / 86400), h = Math.floor(s % 86400 / 3600), m = Math.floor(s % 3600 / 60);
      return (d ? t("status.dur.days", { n: d }) + " " : "") + (d || h ? t("status.dur.hours", { n: h }) + " " : "") + t("status.dur.minutes", { n: m });
    }
    function size(v) { return v >= GB ? I18N.num(v / GB, 1) + " GB" : I18N.num(v / MB, 0) + " MB"; }
    // kv fills a table; a value is a text or a function filling the cell. Empty values are left out.
    function kv(table, list) {
      table.textContent = "";
      list.forEach(function(x) {
        if (x[1] == null || x[1] === "") return;
        var tr = make("tr", "", table);
        make("td", "", tr, x[0]);
        var td = make("td", "", tr);
        if (typeof x[1] === "function") x[1](td); else td.textContent = x[1];
      });
      return table.rows.length;
    }
    function renderInfo(p) {
      var i = p.info || {}, os = null, ips = null;
      var osText = [i.os, i.bits ? t("status.pi.info.bits", { n: i.bits }) : ""].filter(Boolean).join(", ");
      if (osText || i.kernel) os = function(td) {
        td.textContent = osText;
        if (i.kernel) make("span", "small", td, t("status.pi.info.kernel", { v: i.kernel }));
      };
      if (i.ips && i.ips.length) ips = i.ips.map(function(a) { return t("status.pi.line." + (a.kind === "wlan" ? "wlan" : "lan")) + " " + a.addr; }).join("\n");
      var left = kv($("pi-info-l"), [
        [t("status.pi.info.model"), i.model],
        [t("status.pi.info.mem"), has(i.mem_total_bytes) ? size(i.mem_total_bytes) : null],
        [t("status.pi.info.os"), os],
        [t("status.pi.info.hostname"), i.hostname]]);
      var right = kv($("pi-info-r"), [
        [t("status.pi.info.ip"), ips],
        [t("status.pi.info.uptime"), has(i.uptime_s) ? dur(i.uptime_s) : null],
        [t("status.pi.power"), p.undervoltage ? function(td) { power(td, p.undervoltage); } : null]]);
      $("pi-info-l").hidden = !left;
      $("pi-info-r").hidden = !right;
      $("pi-info").className = left && right ? "" : "one";
      $("pi-info").hidden = !left && !right;
    }
    function power(out, u) {
      if (u.now) make("span", "bad", out, "✗ " + t("status.pi.power_now"));
      else if (u.seen) make("span", "warn", out, "! " + t("status.pi.power_seen", { time: I18N.dateTime(u.last_ms) }));
      else {
        make("span", "ok", out, "✓ OK");
        out.appendChild(document.createTextNode(" – " + t("status.pi.power_ok")));
      }
    }

    // ---- large chart ----
    var buttons = RANGES.map(function(name) {
      var b = make("button", "", $("pi-ranges"), t("reception.range." + name));
      b.type = "button";
      b.onclick = function() {
        range = name;
        try { localStorage.setItem(STORE, name); } catch (e) {}
        mark();
        loadBig(true);
      };
      return b;
    });
    function mark() {
      buttons.forEach(function(b, i) {
        b.className = RANGES[i] === range ? "primary" : "";
        b.setAttribute("aria-pressed", String(RANGES[i] === range));
      });
    }
    // Each tile gets its charts when it is opened for the first time.
    function build(tile) {
      if (tile.box) return;
      tile.box = make("div", "", $("pi-charts"));
      tile.charts.forEach(function(c, i) {
        c.host = make("div", i ? "second" : "", tile.box);
        var o = { height: c.height || 240, series: c.series, zero: c.zero !== false, label: c.series[0].name };
        c.chart = Chart(c.host, o);
      });
      tile.legend = make("div", "", tile.box);
    }
    function select(tile) {
      if (open === tile) return;
      open = tile;
      stored();
      mark();
      TILES.forEach(function(x) {
        x.button.setAttribute("aria-pressed", String(x === tile));
        if (x.box) x.box.hidden = x !== tile;
      });
      $("pi-title").textContent = title(tile);
      build(tile);
      tile.box.hidden = false;
      loadBig(true);
    }
    function scaled(series, factor) {
      var out = {};
      ["avg", "min", "max"].forEach(function(f) { out[f] = series[f].map(function(v) { return v == null ? null : v * factor; }); });
      return out;
    }
    // summary is lowest, mean and highest value of one line, null without any value.
    function summary(s) {
      var lo = null, hi = null, sum = 0, n = 0;
      s.avg.forEach(function(v, i) {
        if (!has(v)) return;
        sum += v; n++;
        if (lo == null || s.min[i] < lo) lo = s.min[i];
        if (hi == null || s.max[i] > hi) hi = s.max[i];
      });
      return n ? { low: lo, avg: sum / n, high: hi } : null;
    }
    function renderBig(tile, data) {
      var legend = [], lines = [];
      var shown = tile.charts.filter(function(c) { return !c.show || c.show(data); });
      var count = shown.reduce(function(n, c) { return n + c.series.length; }, 0);
      tile.charts.forEach(function(c, i) {
        c.host.hidden = shown.indexOf(c) < 0;
        if (c.host.hidden) return c.chart.set(null);
        // the first chart is lower when there is a second one below it
        if (!i && !c.height) c.chart.options.height = shown.length > 1 ? 170 : 240;
        var series = c.keys.map(function(k) { return scaled(data.series[k], c.factor || 1); });
        c.chart.set({ t: data.t, step_s: data.step_s, series: series });
        c.series.forEach(function(s, i) {
          legend.push({ name: s.name, color: s.color });
          lines.push({ opt: s, sum: summary(series[i]) });
        });
      });
      // one line needs no legend, its title says what it is
      if (count > 1) Chart.legend(tile.legend, legend);
      var out = $("pi-summary");
      out.textContent = "";
      lines.forEach(function(l) {
        if (!l.sum) return;
        var row = make("div", "", out);
        ["low", "avg", "high"].forEach(function(what) {
          var item = make("span", "", row, (count > 1 ? t("status.pi." + what + "_of", { line: l.opt.short }) : t("status.pi." + what)) + " ");
          make("b", "", item, l.opt.format(l.sum[what]));
        });
      });
      $("pi-spread").hidden = !lines.some(function(l) { return l.sum; });
      renderCores(tile, data);
    }

    // ---- per core ----
    var cores = null; // [{cell, chart, high}], built when first needed
    function buildCores() {
      if (cores) return;
      cores = CORE_KEYS.map(function(k, i) {
        var name = t("status.pi.core", { n: i + 1 });
        var cell = make("div", "", $("pi-cores-grid"));
        make("div", "name", cell, name);
        var chart = Chart(make("div", "", cell), { height: 90, label: name, cover: [0, 100],
          series: [{ name: name, color: "var(--c1)", format: percent, spread: true, spreadAlways: true }] });
        return { cell: cell, chart: chart, high: make("div", "high", cell) };
      });
    }
    // renderCores shows the cores with values in the period, nothing with fewer than two.
    function renderCores(tile, data) {
      var with_ = tile.cores ? CORE_KEYS.filter(function(k) { return data.series[k] && summary(data.series[k]); }) : [];
      $("pi-cores").hidden = with_.length < 2;
      if (with_.length < 2) return;
      buildCores();
      CORE_KEYS.forEach(function(k, i) {
        var c = cores[i], s = data.series[k], sum = s && summary(s);
        c.cell.hidden = !sum;
        if (!sum) return;
        c.chart.set({ t: data.t, step_s: data.step_s, series: [s] });
        c.high.textContent = t("status.pi.high") + " ";
        make("b", "", c.high, percent(sum.high));
      });
    }

    // ---- loading ----
    function metrics(name, keys) {
      return fetch(I18N.url("/api/metrics?range=" + name + "&keys=" + keys)).then(function(r) {
        if (!r.ok) return r.text().then(function(body) { throw new Error(body.trim() || t("common.error_code", { code: r.status })); });
        return r.json();
      }, function() { throw new Error(t("common.unreachable")); });
    }
    function loadSparks() {
      sparkLoaded = Date.now();
      metrics("24h", SPARK_KEYS).then(function(data) {
        history = data;
        TILES.forEach(spark);
        renderTiles();
      }).catch(function() {}); // the page already says if the service is gone
    }
    // fresh: another tile or range; the old curve must not stay under the new heading.
    function loadBig(fresh) {
      if (!open) return;
      var tile = open, id = ++request;
      bigLoaded = Date.now();
      if (fresh) {
        tile.charts.forEach(function(c) { c.chart.set(null); });
        $("pi-summary").textContent = "";
        $("pi-spread").hidden = true;
        $("pi-cores").hidden = true;
        $("pi-err").textContent = "";
      }
      var keys = [].concat.apply([], tile.charts.map(function(c) { return c.keys; }));
      if (tile.cores) keys = keys.concat(CORE_KEYS);
      metrics(range, keys.join(",")).then(function(data) {
        if (id !== request) return; // another tile or range has been chosen meanwhile
        $("pi-err").textContent = "";
        renderBig(tile, data);
      }).catch(function(e) {
        if (id === request) $("pi-err").textContent = e.message;
      });
    }
    // The courses are updated only while the page can be seen; long ranges change
    // slowly and are costly to read.
    function due() {
      if (!shown || document.hidden) return;
      if (Date.now() - sparkLoaded >= 59000) loadSparks();
      var every = ["30d", "90d", "1y", "max"].indexOf(range) >= 0 ? 600000 : 60000;
      if (open && Date.now() - bigLoaded >= every - 1000) loadBig(false);
    }
    document.addEventListener("visibilitychange", due);
    setInterval(due, 5000);

    return {
      update: function(pi) {
        $("pi").hidden = !pi;
        shown = !!pi;
        if (!pi) return;
        values = pi;
        sd = pi.sd_card;
        renderTiles();
        renderInfo(pi);
        if (!open) select(TILES[0]);
        due();
      }
    };
  }
  window.PiCard = PiCard;
})();
