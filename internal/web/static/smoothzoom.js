/* Smooth, fine-grained wheel / trackpad zoom for Leaflet 1.9 (K6-6). Own code, no dependency.
   Replaces Leaflet's scrollWheelZoom (which jumps in steps): every wheel event moves a goal zoom,
   and the map follows it frame by frame. Leaflet's internal _moveStart/_move/_moveEnd are used (as
   Leaflet's own pinch zoom does), so tiles are scaled instead of reloaded and one gesture fires
   exactly one zoomstart/zoomend. Map options to use: scrollWheelZoom:false, zoomSnap:0, zoomDelta:0.25.
   Usage: ADSBSmoothZoom.attach(map); */
(function() {
  "use strict";
  /* ---- tuning: change here ---- */
  var WHEEL_PER_PX = 0.0025;  // mouse wheel / two-finger scroll: 100 px (one notch) = 0.25 zoom level
  var PINCH_PER_PX = 0.012;   // trackpad pinch in Chrome/Firefox (wheel event with ctrlKey)
  var LINE_PX = 33, PAGE_PX = 800; // deltaMode 1 (lines, Firefox: 3 lines per notch) / 2 (pages) in px
  var MAX_STEP = 1;           // one event never moves the goal by more than this many zoom levels
  var EASE = 0.25;            // share of the remaining distance covered per frame (smaller = softer)
  var DONE = 0.001;           // stop when this close to the goal

  function attach(map) {
    var el = map.getContainer();
    var goal = null, frame = 0, moving = false, anchorPt = null, anchorLL = null, lastZ = null, lastC = null, gestureBase = null;

    function clamp(z) { return Math.max(map.getMinZoom(), Math.min(map.getMaxZoom(), z)); }
    function finish() {
      if (frame) cancelAnimationFrame(frame);
      frame = 0; goal = null;
      if (moving) { moving = false; map._moveEnd(true); }
    }
    function step() {
      frame = 0;
      if (goal === null) return;
      // something else (drag, button, setView) moved the map since our last frame: let it win
      if (moving && (map.getZoom() !== lastZ || !map.getCenter().equals(lastC, 1e-9))) { moving = false; goal = null; return; }
      var z0 = map.getZoom(), z = z0 + (goal - z0) * EASE;
      if (Math.abs(goal - z) < DONE) z = goal;
      // keep the point under the mouse fixed
      var off = anchorPt.subtract(map.getSize().divideBy(2));
      var c = map.unproject(map.project(anchorLL, z).subtract(off), z);
      if (!moving) { map._stop(); map._moveStart(true, false); moving = true; }
      map._move(c, z);
      lastZ = map.getZoom(); lastC = map.getCenter();
      if (z === goal) finish(); else frame = requestAnimationFrame(step);
    }
    function zoomTo(target, ev) {
      anchorPt = ev.clientX == null ? map.getSize().divideBy(2) : map.mouseEventToContainerPoint(ev);
      anchorLL = map.containerPointToLatLng(anchorPt);
      goal = clamp(target);
      if (!frame) frame = requestAnimationFrame(step);
    }

    el.addEventListener("wheel", function(ev) {
      ev.preventDefault(); // no page scroll, no browser zoom on pinch
      if (map._animatingZoom) return; // + / − animation still running
      var px = ev.deltaY * (ev.deltaMode === 1 ? LINE_PX : ev.deltaMode === 2 ? PAGE_PX : 1);
      var d = Math.max(-MAX_STEP, Math.min(MAX_STEP, -px * (ev.ctrlKey ? PINCH_PER_PX : WHEEL_PER_PX)));
      if (d) zoomTo((goal === null ? map.getZoom() : goal) + d, ev);
    }, { passive:false });

    // Safari (macOS) reports trackpad pinch as gesture events with a scale factor; touch devices use Leaflet's touchZoom
    if (!L.Browser.touchNative) {
      el.addEventListener("gesturestart", function(ev) { ev.preventDefault(); gestureBase = goal === null ? map.getZoom() : goal; });
      el.addEventListener("gesturechange", function(ev) {
        ev.preventDefault();
        if (gestureBase === null || map._animatingZoom || !(ev.scale > 0)) return;
        zoomTo(gestureBase + Math.log(ev.scale) / Math.LN2, ev);
      });
      el.addEventListener("gestureend", function(ev) { ev.preventDefault(); gestureBase = null; });
    }
  }

  window.ADSBSmoothZoom = { attach: attach };
})();
