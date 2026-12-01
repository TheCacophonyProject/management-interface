#!/bin/bash
set -e

# --- Configuration ---
# Define all services and what systemd action should be taken.
# Format is "service.name:<none|restart|start>"
# managementd is started by managementd.socket when something connects to it.
SERVICES_TO_MANAGE=(
    "managementd.socket:start"
)

# Earlier versions started managementd.service at boot. That's the socket's job
# now, so stop that. If managementd is running (an upgrade) it still holds the
# port, so the socket can't be started yet. It takes over the next time
# managementd.service is restarted (it Wants= the socket), or at the next boot.
systemctl disable managementd.service 2>/dev/null || true
if systemctl is-active --quiet managementd.service; then
    SERVICES_TO_MANAGE=("managementd.socket:none")
fi

# Extract just the service names for the check
service_files=()
for config in "${SERVICES_TO_MANAGE[@]}"; do
    service_files+=("${config%%:*}")
done

# Check all services at once to see if a reload is needed
if systemctl show "${service_files[@]}" --property=NeedDaemonReload | grep -q 'yes'; then
    echo "systemd reports unit files have changed. Running daemon-reload..."
    systemctl daemon-reload
else
    echo "No service file changes detected. Skipping daemon-reload."
fi

# Process each service based on the configuration array
for service_config in "${SERVICES_TO_MANAGE[@]}"; do
    SERVICE_NAME=${service_config%%:*}
    ACTION=${service_config##*:}

    echo "Processing service: $SERVICE_NAME"

    if ! systemctl is-enabled --quiet "$SERVICE_NAME"; then
        echo "Enabling '$SERVICE_NAME'..."
        systemctl enable "$SERVICE_NAME"
    else
        echo "Service '$SERVICE_NAME' is already enabled."
    fi

    if [ "$ACTION" = "start" ]; then
        echo "Starting '$SERVICE_NAME'..."
        systemctl start "$SERVICE_NAME"
    elif [ "$ACTION" = "restart" ]; then
        echo "Restarting '$SERVICE_NAME'..."
        systemctl restart "$SERVICE_NAME"
    fi
done

echo "Post-installation script finished."
