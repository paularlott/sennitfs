#!/bin/sh
# Rebuilds what the web UI serves from other sources. The results are committed,
# so building Sennit needs only Go. Run this after changing web/input.css or the
# classes used in internal/ui/assets/index.html or app.js.
#
#   internal/ui/assets/app.css        Tailwind CSS v4 (built with 4.3.5)
#   internal/ui/assets/alpine.min.js  @alpinejs/csp 3.15.12, dist/cdn.min.js
#
# Alpine's CSP build is used so that the page's Content-Security-Policy needs no
# 'unsafe-eval'. Its licence is in web/ALPINE-LICENSE.
#
# Nothing is installed: point these at node_modules folders that are already
# there (npm install @tailwindcss/cli tailwindcss @alpinejs/csp elsewhere).
#
#   TAILWIND_MODULES  holds tailwindcss and .bin/tailwindcss
#   ALPINE            is the Alpine file to copy; unset, the committed one stays
set -eu

here=$(cd "$(dirname "$0")" && pwd)
assets="$here/../internal/ui/assets"
modules=${TAILWIND_MODULES:-$here/node_modules}

if [ ! -x "$modules/.bin/tailwindcss" ]; then
	echo "no Tailwind CLI in $modules/.bin: set TAILWIND_MODULES" >&2
	exit 1
fi
# NODE_PATH is how @import "tailwindcss" is found outside this folder.
NODE_PATH="$modules" "$modules/.bin/tailwindcss" -i "$here/input.css" -o "$assets/app.css" --minify

if [ -n "${ALPINE:-}" ]; then
	cp "$ALPINE" "$assets/alpine.min.js"
fi
