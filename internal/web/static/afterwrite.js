"use strict";
/* On a Raspberry Pi the server answers with what is stored and writes waiting data in the
   background (SPEC 8). afterWrite calls again() once when that write is done; it does nothing
   if none is running. */
function afterWrite(again) {
  var tries = 0;
  (function ask() {
    fetch("/api/status").then(function(r) { return r.json(); }).then(function(s) {
      if (s.db && s.db.writing) { if (++tries < 60) setTimeout(ask, 1000); }
      else if (tries) again();
    }).catch(function() {});
  })();
}
