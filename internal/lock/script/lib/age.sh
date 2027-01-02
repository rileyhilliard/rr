# shellcheck disable=SC2154 # build.go sets the variables
# When something gave its last sign of life.

# mtime FILE prints when FILE was last written, in Unix seconds, or 0 when it's
# missing or neither GNU nor BSD stat works.
mtime() { stat -c %Y "$1" 2>/dev/null || stat -f %m "$1" 2>/dev/null || echo 0; }

# last_sign DIR prints when the run in DIR gave its last sign of life. One without an
# info.json is broken, and goes by its own age, or it would stay forever.
last_sign() {
	at=$(mtime "$1/info.json")
	if [ "$at" -gt 0 ]; then echo "$at"; else mtime "$1"; fi
}
