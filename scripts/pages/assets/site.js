// cwm landing page: the only script (CSP script-src 'self'). Optional: the page
// works without it. 1) With prefers-reduced-motion the autoplaying film is
// stopped for certain (CSS already swaps in a paused copy). 2) Copy buttons on
// the install one-liners.
(function () {
  "use strict";
  var mq = window.matchMedia ? window.matchMedia("(prefers-reduced-motion: reduce)") : null;
  var film = document.querySelector("video.v-motion");
  function apply() {
    if (!film || !mq || !mq.matches) return;
    film.removeAttribute("autoplay");
    film.preload = "none";
    film.pause();
  }
  apply();
  if (mq && mq.addEventListener) mq.addEventListener("change", apply);

  if (!navigator.clipboard) return;
  document.querySelectorAll(".shell pre").forEach(function (pre) {
    var code = pre.querySelector("code");
    if (!code) return;
    var b = document.createElement("button");
    b.type = "button";
    b.className = "copy";
    b.textContent = "Copy";
    b.setAttribute("aria-label", "Copy: " + code.textContent);
    b.addEventListener("click", function () {
      navigator.clipboard.writeText(code.textContent).then(function () {
        b.textContent = "Copied";
        setTimeout(function () { b.textContent = "Copy"; }, 1600);
      });
    });
    pre.appendChild(b);
  });
})();
