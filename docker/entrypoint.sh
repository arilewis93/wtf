#!/bin/sh
set -e

# Bind mounts are often root-owned on the host; the app runs as gowauser and SQLite
# needs write access (DB + WAL). Fix ownership at start (requires container root).
for d in /app/storages /app/statics /app/statics/qrcode /app/statics/senditems /app/statics/media; do
	[ -d "$d" ] || mkdir -p "$d"
	# Match pkg/utils.CreateFolder's own 0700 (owner only): mkdir -p is a
	# no-op on a directory that already exists, so a directory created HERE,
	# before the Go process ever calls CreateFolder, never gets tightened by
	# it. Left at mkdir's default this is world-readable+listable, and for
	# statics/qrcode specifically that is one directory away from a live
	# WhatsApp pairing QR code: the vendored qrcode library writes it 0644
	# regardless, so the directory is the only control available.
	chmod 0700 "$d" 2>/dev/null || true
	chown -R gowauser:gowa "$d" 2>/dev/null || true
done

exec su-exec gowauser /app/whatsapp "$@"
