#!/bin/sh
# Rebuilds cmd/px/web/tailwind.css, the page's only stylesheet dependency.
# Run it after changing classes in cmd/px/web/*.js or *.html. Needs node.
set -e
root=$(cd "$(dirname "$0")/.." && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
cd "$tmp"
npm init -y >/dev/null
npm i tailwindcss@4 @tailwindcss/cli@4 >/dev/null 2>&1
printf '@import "tailwindcss";\n@source "%s/cmd/px/web";\n' "$root" > in.css
npx @tailwindcss/cli -i in.css -o "$root/cmd/px/web/tailwind.css" --minify
