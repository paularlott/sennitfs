// The documentation of the API: Redoc draws it from openapi.yaml. Nothing comes from another server.
import { init } from './redoc.js';

// As light or dark as the web UI is. Redoc keeps its own choice in redoc.colorMode.
try {
  const t = localStorage.getItem('sennit-theme');
  const dark = t === 'dark' || t !== 'light' && matchMedia('(prefers-color-scheme: dark)').matches;
  localStorage.setItem('redoc.colorMode', dark ? 'dark' : 'light');
} catch (e) { /* no storage: Redoc follows the system */ }

init(new URL('openapi.yaml', import.meta.url).href, {
  disableTelemetry: true,
  router: 'hash',
  schemasExpansionLevel: 2,
}, document.getElementById('redoc'));
