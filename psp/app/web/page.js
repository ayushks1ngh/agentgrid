// What every page runs first (ADR-080). It is loaded in <head>, before the page draws. Agentgrid
// is dark only (ADR-097): every page draws dark, whatever the system or an old saved choice says.
// Pages carry no inline script: the security policy allows only script files from this site.
(function () {
  document.documentElement.dataset.theme = 'dark';
  try { localStorage.removeItem('openupi.theme'); } catch (e) { /* nothing was saved */ }
  // The cookie notice (ADR-097), the same file the website loads.
  var ck = document.createElement('script');
  ck.src = '/cookies.js'; ck.defer = true;
  document.head.appendChild(ck);

  function wire() {
    // Old theme switches, if a page still has one, are removed.
    var toggles = document.querySelectorAll('.theme-toggle');
    for (var i = 0; i < toggles.length; i++) toggles[i].remove();
    // Forms that a script handles: Enter must not reload the page.
    var forms = document.querySelectorAll('form[data-no-submit]');
    for (var j = 0; j < forms.length; j++) forms[j].addEventListener('submit', function (e) { e.preventDefault(); });
  }
  if (document.readyState === 'loading') document.addEventListener('DOMContentLoaded', wire); else wire();
})();
