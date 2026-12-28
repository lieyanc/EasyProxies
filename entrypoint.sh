#!/bin/sh
# Auto-generate config and fix permissions, then start easy-proxies

CONFIG_DIR="/app"
CONFIG_FILE="$CONFIG_DIR/config.yaml"
NODES_FILE="$CONFIG_DIR/nodes.txt"
EXAMPLE_CONFIG="/app/config.example.yaml"
EXAMPLE_NODES="/app/nodes.example"

# Get current user uid/gid for permission fix
CURRENT_UID=$(id -u 2>/dev/null || echo "10001")
CURRENT_GID=$(id -g 2>/dev/null || echo "10001")

# Auto-create nodes.txt if not exists (config.yaml is self-released by easy-proxies with randomized passwords and 0600 permissions)
if [ ! -f "$NODES_FILE" ]; then
    cp "$EXAMPLE_NODES" "$NODES_FILE"
    chmod 600 "$NODES_FILE" 2>/dev/null || true
    echo "[easy-proxies] Generated default nodes.txt from $EXAMPLE_NODES"
fi

# Fix ownership of mounted files so the current user can access them
chown -R "$CURRENT_UID:$CURRENT_GID" /app 2>/dev/null || true

exec /app/easy-proxies "$@"
