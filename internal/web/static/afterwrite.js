"use strict";
/* On a Raspberry Pi the server answers with what is stored and writes waiting data in the
   background (SPEC 8). afterWrite calls again() once when that write is done; writes is the
   counter of the answer that is shown: if it is still the same, there is nothing new. */
function afterWrite(writes, again) {
  var tries = 0;
  (function ask() {
    fetch("/api/status").then(function(r) { return r.json(); }).then(function(s) {
      if (!s.db) return;
      if (s.db.writing) { if (++tries < 60) setTimeout(ask, 1000); }
      else if (s.db.writes !== writes) again();
    }).catch(function() {});
  })();
}
