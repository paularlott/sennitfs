/* Runs before the page is drawn, so that it doesn't flash in the other mode. */
'use strict';
try {
  const t = localStorage.getItem('sennit-theme');
  if (t === 'light' || t === 'dark') document.documentElement.dataset.theme = t;
} catch (e) { /* no storage: the system's mode is used */ }
