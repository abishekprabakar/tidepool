// Keeps a page current while a regression is running.
//
// An element with a data-live-url attribute is refreshed from that URL every
// two seconds: the server sends the same HTML it would have put there on a
// reload. The refreshing stops once the new content says the regression has
// finished (it then contains an element with data-finished), and it pauses
// while the tab is in the background.
//
// Without this script the pages work the same; they just have to be
// reloaded by hand.
(function () {
  "use strict";

  var REFRESH_MILLISECONDS = 2000;

  var region = document.querySelector("[data-live-url]");
  if (!region) {
    return;
  }

  var timer = window.setInterval(refresh, REFRESH_MILLISECONDS);

  function refresh() {
    if (document.hidden) {
      return;
    }
    fetch(region.getAttribute("data-live-url"), { credentials: "same-origin" })
      .then(function (response) {
        if (!response.ok) {
          throw new Error("status " + response.status);
        }
        return response.text();
      })
      .then(function (html) {
        region.innerHTML = html;
        if (region.querySelector("[data-finished]")) {
          window.clearInterval(timer);
        }
      })
      .catch(function () {
        // The coordinator may be restarting. Keep the last content and try
        // again at the next tick.
      });
  }
})();
