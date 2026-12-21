#!/bin/sh

# Color definitions for terminal output
RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[0;33m'
BLUE='\033[0;34m'
PURPLE='\033[0;35m'
CYAN='\033[0;36m'
WHITE='\033[1;37m'
NC='\033[0m' # No Color

# Logging functions
log_info() {
    echo -e "${NC} $1"
}

log_success() {
    echo -e "${GREEN}${NC} $1"
}

log_warning() {
    echo -e "${YELLOW}[WARNING]${NC} $1"
}

log_error() {
    echo -e "${RED}[ERROR]${NC} $1"
}

log_step() {
    echo -e "${NC} $1"
}

log_config() {
    echo -e "${CYAN}[CONFIG]${NC} $1"
}

# $EUID 是 bash 专有变量, ash/dash 下未定义, 补 POSIX 回退
EUID=${EUID:-$(id -u)}

# Default values
service_name="komari-agent"
target_dir="/opt/komari"
github_proxy=""
install_version="" # New parameter for specifying version
install_dir_specified=false
force_replace=false
release_repository="wugan666/komari-agent"
agent_variant="go" # go: full agent; rust: slim Linux agent (metrics and ping only)
service_user="${SUDO_USER:-$(id -un)}"
user_service=false

# Detect OS
os_type=$(uname -s)
case $os_type in
    Darwin)
        os_name="darwin"
        target_dir="/usr/local/komari"  # Use /usr/local on macOS
        # Check if we can write to /usr/local, fallback to user directory
        if [ ! -w "/usr/local" ] && [ "$EUID" -ne 0 ]; then
            target_dir="$HOME/.komari"
            log_info "No write permission to /usr/local, using user directory: $target_dir"
        fi
        ;;
    Linux)
        os_name="linux"
        ;;
    FreeBSD)
        os_name="freebsd"
        ;;
    MINGW*|MSYS*|CYGWIN*)
        os_name="windows"
        target_dir="/c/komari"  # Use C:\komari on Windows
        ;;
    *)
        log_error "Unsupported operating system: $os_type"
        exit 1
        ;;
esac

# Parse install-specific arguments
komari_args=""
# [[ ]] -> [ ] (POSIX)
while [ $# -gt 0 ]; do
    case $1 in
        --install-dir)
            target_dir="$2"
            install_dir_specified=true
            shift 2
            ;;
        --install-service-name)
            service_name="$2"
            shift 2
            ;;
        --install-ghproxy)
            github_proxy="$2"
            shift 2
            ;;
        --install-version)
            install_version="$2"
            shift 2
            ;;
        --install-force)
            force_replace=true
            shift
            ;;
        --install-no-mirror) # 默认已禁用自动镜像，保留原有安装参数。
            shift
            ;;
        --install-variant)
            agent_variant="$2"
            shift 2
            ;;
        --install*)
            log_warning "Unknown install parameter: $1"
            shift
            ;;
        *)
            # Non-install arguments go to komari_args
            komari_args="$komari_args $1"
            shift
            ;;
    esac
done

# Remove leading space from komari_args if present
komari_args="${komari_args# }"

case "$agent_variant" in
    go) ;;
    rust)
        if [ "$os_name" != "linux" ]; then
            log_error "The Rust agent (--install-variant rust) supports Linux only"
            exit 1
        fi
        if [ "$release_repository" = "wugan666/komari-agent" ]; then
            release_repository="wugan666/komari-agent-rs"
        fi
        ;;
    *)
        log_error "Unknown --install-variant: $agent_variant (expected go or rust)"
        exit 1
        ;;
esac

# A direct, unprivileged installation belongs entirely to the invoking user.
if [ "$EUID" -ne 0 ] && [ "$install_dir_specified" = false ]; then
    case "$os_name" in
        linux|freebsd)
            target_dir="${XDG_DATA_HOME:-$HOME/.local/share}/komari"
            ;;
    esac
fi

komari_agent_path="${target_dir}/agent"

# User services are the only service type a non-root Linux installation can manage.
if [ "$EUID" -ne 0 ] && [ "$os_name" = "linux" ]; then
    if command -v systemctl >/dev/null 2>&1 && systemctl --user show-environment >/dev/null 2>&1; then
        user_service=true
    else
        log_error "A non-root Linux installation requires a running systemd user session"
        log_info "Log in through systemd or install with elevated privileges."
        exit 1
    fi
fi

echo -e "${WHITE}===========================================${NC}"
echo -e "${WHITE}    Komari Agent Installation Script     ${NC}"
echo -e "${WHITE}===========================================${NC}"
echo ""
log_config "Installation configuration:"
log_config "  Service name: ${GREEN}$service_name${NC}"
log_config "  Service user: ${GREEN}$service_user${NC}"
log_config "  Install directory: ${GREEN}$target_dir${NC}"
log_config "  GitHub proxy: ${GREEN}${github_proxy:-(direct)}${NC}"
log_config "  Release repository: ${GREEN}$release_repository${NC}"
log_config "  Agent variant: ${GREEN}$agent_variant${NC}"
if [ -n "$github_proxy" ]; then
    case "$github_proxy" in
        https://*) github_proxy=${github_proxy%/} ;;
        *) log_error "GitHub proxy must use HTTPS"; exit 1 ;;
    esac
    log_warning "The explicitly selected proxy can replace both binaries and checksums. Use only a proxy you trust."
fi
log_config "  Binary arguments: ${GREEN}$komari_args${NC}"
if [ -n "$install_version" ]; then
    log_config "  Specified agent version: ${GREEN}$install_version${NC}"
else
    log_config "  Agent version: ${GREEN}Latest${NC}"
fi
echo ""

# Panel endpoint and token this installation will use.
new_endpoint=""
new_token=""
prev_arg=""
for arg in $komari_args; do
    case "$prev_arg" in
        -e|--endpoint) new_endpoint="$arg" ;;
        -t|--token) new_token="$arg" ;;
    esac
    case "$arg" in
        --endpoint=*) new_endpoint="${arg#--endpoint=}" ;;
        --token=*) new_token="${arg#--token=}" ;;
    esac
    prev_arg="$arg"
done

# Print the value of an agent option from a systemd unit's ExecStart line.
unit_arg() {
    sed -n 's/^ExecStart=//p' "$1" | head -n 1 | awk -v s="$2" -v l="$3" '{
        for (i = 1; i <= NF; i++) {
            if (($i == s || $i == l) && i < NF) { print $(i + 1); exit }
            if (index($i, l "=") == 1) { print substr($i, length(l) + 2); exit }
        }
    }'
}

# The token of a unit: from its arguments, or from the root-only config file
# that agents 2.0.6+ move it into.
unit_token() {
    value=$(unit_arg "$1" -t --token)
    if [ -z "$value" ]; then
        config=$(unit_arg "$1" --config --config)
        if [ -n "$config" ] && [ -f "$config" ]; then
            value=$(sed -n 's/.*"token":"\([^"]*\)".*/\1/p' "$config" | head -n 1)
        fi
    fi
    printf '%s' "$value"
}

# Several agents can share one machine as long as each has its own service
# name. Refuse to silently take over a service that reports to another panel.
check_panel_conflict() {
    own_unit="/etc/systemd/system/${service_name}.service"
    if [ "$user_service" = true ] || [ "$force_replace" = true ] || [ -z "$new_endpoint" ] || [ ! -f "$own_unit" ]; then
        return 0
    fi
    old_endpoint=$(unit_arg "$own_unit" -e --endpoint)
    if [ -n "$old_endpoint" ] && [ "${old_endpoint%/}" != "${new_endpoint%/}" ]; then
        log_error "Service ${service_name} already reports to a different panel: ${old_endpoint}"
        log_info "Installing now would replace that agent. To run both side by side, add:"
        log_info "  --install-service-name komari-agent-<name> --install-dir /opt/komari-<name>"
        log_info "To replace it on purpose, add --install-force."
        exit 1
    fi
}

# Two agents with the same panel and token keep disconnecting each other, so a
# differently named service that duplicates this installation is removed.
remove_duplicate_agents() {
    if [ "$user_service" = true ] || [ -z "$new_token" ] || [ -z "$new_endpoint" ] || [ ! -d /etc/systemd/system ]; then
        return 0
    fi
    for unit in /etc/systemd/system/*.service; do
        if [ ! -f "$unit" ] || [ "$unit" = "/etc/systemd/system/${service_name}.service" ]; then
            continue
        fi
        if [ "$(unit_token "$unit")" != "$new_token" ]; then
            continue
        fi
        other_endpoint=$(unit_arg "$unit" -e --endpoint)
        if [ "${other_endpoint%/}" != "${new_endpoint%/}" ]; then
            continue
        fi
        other_service=$(basename "$unit" .service)
        log_warning "Service ${other_service} uses the same panel and token; removing it so only one agent reports for this node."
        systemctl stop "${other_service}.service" 2>/dev/null || true
        systemctl disable "${other_service}.service" 2>/dev/null || true
        rm -f "$unit"
        systemctl daemon-reload
    done
}

check_panel_conflict

# Function to uninstall the previous installation
uninstall_previous() {
    log_step "Checking for previous installation..."
    
    # Stop and disable service if it exists
    if [ "$user_service" = true ]; then
        if systemctl --user list-unit-files | grep -q "${service_name}.service"; then
            log_info "Stopping and disabling existing systemd user service..."
            systemctl --user stop "${service_name}.service" || true
            systemctl --user disable "${service_name}.service" || true
            rm -f "${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user/${service_name}.service"
            systemctl --user daemon-reload
        fi
    elif command -v systemctl >/dev/null 2>&1 && systemctl list-unit-files | grep -q "${service_name}.service"; then
        log_info "Stopping and disabling existing systemd service..."
        systemctl stop ${service_name}.service
        systemctl disable ${service_name}.service
        rm -f "/etc/systemd/system/${service_name}.service"
        systemctl daemon-reload
    elif command -v rc-service >/dev/null 2>&1 && [ -f "/etc/init.d/${service_name}" ]; then
        log_info "Stopping and disabling existing OpenRC service..."
        rc-service ${service_name} stop
        rc-update del ${service_name} default
        rm -f "/etc/init.d/${service_name}"
    elif command -v uci >/dev/null 2>&1 && [ -f "/etc/init.d/${service_name}" ]; then
        log_info "Stopping and disabling existing procd service..."
        /etc/init.d/${service_name} stop
        /etc/init.d/${service_name} disable
        rm -f "/etc/init.d/${service_name}"
    elif command -v initctl >/dev/null 2>&1 && [ -f "/etc/init/${service_name}.conf" ]; then
        log_info "Stopping and removing existing upstart service..."
        initctl stop ${service_name}
        rm -f "/etc/init/${service_name}.conf"
    elif [ "$os_name" = "darwin" ] && command -v launchctl >/dev/null 2>&1; then
        # macOS launchd service - check both system and user locations
        system_plist="/Library/LaunchDaemons/com.komari.${service_name}.plist"
        user_plist="$HOME/Library/LaunchAgents/com.komari.${service_name}.plist"
        
        if [ -f "$system_plist" ]; then
            log_info "Stopping and removing existing system launchd service..."
            launchctl bootout system "$system_plist" 2>/dev/null || true
            rm -f "$system_plist"
        fi
        
        if [ -f "$user_plist" ]; then
            log_info "Stopping and removing existing user launchd service..."
            launchctl bootout gui/$(id -u) "$user_plist" 2>/dev/null || true
            rm -f "$user_plist"
        fi
    fi
    
    # 二进制由验证后的临时文件原子替换，不能预先删除。
}

install_dependencies() {
    log_step "Checking and installing dependencies..."

    local deps="curl"
    local missing_deps=""
    for cmd in $deps; do
        if ! command -v $cmd >/dev/null 2>&1; then
            missing_deps="$missing_deps $cmd"
        fi
    done

    if [ -n "$missing_deps" ]; then
        if [ "$EUID" -ne 0 ]; then
            log_error "Missing required dependencies:$missing_deps"
            log_info "Install them with your system package manager, then run this script again."
            exit 1
        fi
        # Check package manager and install dependencies
        if command -v apt >/dev/null 2>&1; then
            log_info "Using apt to install dependencies..."
            apt update
            apt install -y $missing_deps
        elif command -v yum >/dev/null 2>&1; then
            log_info "Using yum to install dependencies..."
            yum install -y $missing_deps
        elif command -v apk >/dev/null 2>&1; then
            log_info "Using apk to install dependencies..."
            apk add $missing_deps
        elif command -v opkg >/dev/null 2>&1; then # OpenWrt / iStoreOS
            log_info "Using opkg to install dependencies (OpenWrt/iStoreOS)..."
            opkg update
            opkg install $missing_deps
        elif command -v brew >/dev/null 2>&1; then
            log_info "Using Homebrew to install dependencies..."
            brew install $missing_deps
        else
            log_error "No supported package manager found (apt/yum/apk/opkg/brew)"
            exit 1
        fi
        
        # Verify installation
        for cmd in $missing_deps; do
            if ! command -v $cmd >/dev/null 2>&1; then
                log_error "Failed to install $cmd"
                exit 1
            fi
        done
        log_success "Dependencies installed successfully"
    else
        log_success "Dependencies already satisfied"
    fi
}

 
# Install dependencies
install_dependencies

 

# Architecture detection with platform-specific support
arch=$(uname -m)
case $arch in
    x86_64)
        arch="amd64"
        ;;
    aarch64|arm64)
        arch="arm64"
        ;;
    loongarch64|loong64)
        arch="loong64"
        ;;
    riscv64)
        if [ "$os_name" != "linux" ]; then
            log_error "riscv64 is supported on Linux only"
            exit 1
        fi
        arch="riscv64"
        ;;
    i386|i686)
        # x86 (32-bit) support
        case $os_name in
            freebsd|linux|windows)
                arch="386"
                ;;
            *)
                log_error "32-bit x86 architecture not supported on $os_name"
                exit 1
                ;;
        esac
        ;;
    armv7*|armv6*)
        # ARM 32-bit support
        case $os_name in
            freebsd|linux)
                arch="arm"
                ;;
            *)
                log_error "32-bit ARM architecture not supported on $os_name"
                exit 1
                ;;
        esac
        ;;
    *)
        log_error "Unsupported architecture: $arch on $os_name"
        exit 1
        ;;
esac
log_info "Detected OS: ${GREEN}$os_name${NC}, Architecture: ${GREEN}$arch${NC}"

file_name="komari-agent-${os_name}-${arch}"
if [ "$agent_variant" = "rust" ]; then
    file_name="komari-agent-rs-${os_name}-${arch}"
fi
if [ "$os_name" = "windows" ]; then
    file_name="${file_name}.exe"
fi

resolve_snapshot_version() {
    snapshot_api_url="https://api.github.com/repos/${release_repository}/releases?per_page=100"
    if [ -n "$github_proxy" ]; then
        snapshot_api_urls="${github_proxy}/${snapshot_api_url} ${snapshot_api_url}"
    else
        snapshot_api_urls="$snapshot_api_url"
    fi

    for api_url in $snapshot_api_urls; do
        if ! releases_json=$(curl -fsSL --proto '=https' --proto-redir '=https' --connect-timeout 15 --max-time 60 \
            -H "Accept: application/vnd.github+json" \
            -H "User-Agent: komari-agent-installer" \
            "$api_url"); then
            releases_json=""
        fi

        if [ -n "$releases_json" ]; then
            RESOLVED_SNAPSHOT_VERSION=$(printf '%s\n' "$releases_json" |
                grep -o '"tag_name":[[:space:]]*"Snapshot-[^"]*"' |
                sed 's/.*"\(Snapshot-[^"]*\)".*/\1/' |
                LC_ALL=C sort -r |
                head -n 1)
            if [ -n "$RESOLVED_SNAPSHOT_VERSION" ]; then
                return 0
            fi
        fi

        if [ "$api_url" != "$snapshot_api_url" ]; then
            log_warning "Failed to resolve snapshot releases through GitHub proxy, retrying directly."
        fi
    done

    return 1
}

resolve_latest_version() {
    latest_api_url="https://api.github.com/repos/${release_repository}/releases/latest"
    if [ -n "$github_proxy" ]; then
        latest_api_urls="${github_proxy}/${latest_api_url} ${latest_api_url}"
    else
        latest_api_urls="$latest_api_url"
    fi

    for api_url in $latest_api_urls; do
        if release_json=$(curl -fsSL --proto '=https' --proto-redir '=https' --connect-timeout 15 --max-time 60 \
            -H "Accept: application/vnd.github+json" \
            -H "User-Agent: komari-agent-installer" "$api_url"); then
            RESOLVED_LATEST_VERSION=$(printf '%s\n' "$release_json" |
                grep -o '"tag_name":[[:space:]]*"[^"]*"' |
                head -n 1 | sed 's/.*"tag_name":[[:space:]]*"\([^"]*\)".*/\1/')
            if [ -n "$RESOLVED_LATEST_VERSION" ]; then
                return 0
            fi
        fi
        if [ "$api_url" != "$latest_api_url" ]; then
            log_warning "Failed to resolve latest release through GitHub proxy, retrying directly."
        fi
    done
    return 1
}

# 不执行校验文件内容，只接受一个与目标文件名完全匹配的 SHA256 记录。
verify_asset_checksum() {
    checksum_binary=$1
    checksum_file=$2
    checksum_name=$3
    expected_checksum=$(LC_ALL=C awk -v name="$checksum_name" '
        { sub(/\r$/, "") }
        NF == 2 && length($1) == 64 && $1 ~ /^[[:xdigit:]]+$/ && ($2 == name || $2 == "*" name) {
            count++; hash = tolower($1); next
        }
        { invalid = 1 }
        END { if (count != 1 || invalid) exit 1; print hash }
    ' "$checksum_file") || return 1

    if command -v sha256sum >/dev/null 2>&1; then
        actual_checksum=$(sha256sum "$checksum_binary") || return 1
    elif command -v shasum >/dev/null 2>&1; then
        actual_checksum=$(shasum -a 256 "$checksum_binary") || return 1
    elif command -v sha256 >/dev/null 2>&1; then
        actual_checksum=$(sha256 -q "$checksum_binary") || return 1
    elif command -v openssl >/dev/null 2>&1; then
        actual_checksum=$(openssl dgst -sha256 "$checksum_binary") || return 1
        actual_checksum=${actual_checksum##* }
    else
        log_error "SHA256 verification requires sha256sum, shasum, sha256, or openssl."
        return 1
    fi
    actual_checksum=${actual_checksum%% *}
    actual_checksum=$(printf '%s' "$actual_checksum" | tr 'A-F' 'a-f')
    [ "$actual_checksum" = "$expected_checksum" ]
}

if [ -n "${KOMARI_DL_BASE:-}" ]; then
    # Install package served by the Komari controller itself; GitHub is not used.
    dl_base=${KOMARI_DL_BASE%/}
    case "$dl_base" in
        https://*) : ;;
        http://*) log_warning "KOMARI_DL_BASE is not HTTPS; the install package is fetched over plain HTTP." ;;
        *) log_error "KOMARI_DL_BASE must be an http(s) URL: $dl_base"; exit 1 ;;
    esac
    version_file="VERSION"
    if [ "$agent_variant" = "rust" ]; then
        version_file="VERSION-rs"
    fi
    version_to_install=$(curl -fsSL --connect-timeout 15 --max-time 30 "$dl_base/$version_file" 2>/dev/null | tr -dc 'A-Za-z0-9._+-')
    [ -n "$version_to_install" ] || version_to_install="bundled"
    download_url="$dl_base/$file_name"
    log_info "Install source: ${CYAN}$dl_base${NC} (controller, no GitHub)"
else
version_to_install="latest"
if [ -n "$install_version" ]; then
    if [ "$install_version" = "snapshot" ]; then
        log_info "Resolving the latest snapshot version..."
        if ! resolve_snapshot_version; then
            log_error "Failed to resolve the latest snapshot version."
            exit 1
        fi
        version_to_install="$RESOLVED_SNAPSHOT_VERSION"
        log_success "Latest snapshot version: ${GREEN}$version_to_install${NC}"
    else
        log_info "Attempting to install specified version: ${GREEN}$install_version${NC}"
        version_to_install="$install_version"
    fi
else
    log_info "No version specified, installing the latest version."
fi

# 将 latest 固定为具体 tag，避免两次下载跨越不同版本。
if [ "$version_to_install" = "latest" ]; then
    if ! resolve_latest_version; then
        log_error "Failed to resolve the latest version from $release_repository."
        exit 1
    fi
    version_to_install="$RESOLVED_LATEST_VERSION"
fi
case "$version_to_install" in
    ""|.*|*[!A-Za-z0-9._+-]*) log_error "Invalid release tag: $version_to_install"; exit 1 ;;
esac
download_path="download/${version_to_install}"

if [ -n "$github_proxy" ]; then
    # Use proxy for GitHub releases
    download_url="${github_proxy}/https://github.com/${release_repository}/releases/${download_path}/${file_name}"
else
    # Direct access to GitHub releases
    download_url="https://github.com/${release_repository}/releases/${download_path}/${file_name}"
fi
fi

log_step "Creating installation directory: ${GREEN}$target_dir${NC}"
mkdir -p "$target_dir" || exit 1
if [ "$EUID" -eq 0 ] && [ "$service_user" != "root" ]; then
    chown "$service_user" "$target_dir"
fi

# 临时目录位于安装目录，校验成功后的替换不会跨文件系统。
stage_dir=$(mktemp -d "${target_dir}/.komari-install.XXXXXX") || exit 1
cleanup_download() {
    rm -f "$stage_dir/$file_name" "$stage_dir/$file_name.sha256"
    rmdir "$stage_dir" 2>/dev/null || true
}
trap cleanup_download EXIT
trap 'exit 1' HUP INT TERM

log_step "Downloading $file_name from $release_repository ($version_to_install)..."
log_info "URL: ${CYAN}$download_url${NC}"
if ! curl -fL --proto '=https' --proto-redir '=https' --connect-timeout 15 --max-time 300 \
    -o "$stage_dir/$file_name" "$download_url" || [ ! -s "$stage_dir/$file_name" ]; then
    log_error "Binary download failed; the existing installation has not been stopped or replaced."
    exit 1
fi
if ! curl -fsSL --proto '=https' --proto-redir '=https' --connect-timeout 15 --max-time 60 \
    -o "$stage_dir/$file_name.sha256" "${download_url}.sha256" ||
    ! verify_asset_checksum "$stage_dir/$file_name" "$stage_dir/$file_name.sha256" "$file_name"; then
    log_error "SHA256 verification failed or checksum is missing; the existing installation has not been stopped or replaced."
    exit 1
fi
log_success "SHA256 verification passed."
chmod +x "$stage_dir/$file_name" || exit 1
if [ "$EUID" -eq 0 ] && [ "$service_user" != "root" ]; then
    chown "$service_user" "$stage_dir/$file_name" || exit 1
fi
uninstall_previous
remove_duplicate_agents
if ! mv -f "$stage_dir/$file_name" "$komari_agent_path"; then
    log_error "Failed to replace the agent binary. Check the existing service before retrying."
    exit 1
fi
log_success "Komari-agent installed to ${GREEN}$komari_agent_path${NC}"

# Detect init system and configure service
log_step "Configuring system service..."

# Function to detect actual init system
detect_init_system() {
    # Check if running on NixOS (special case)
    if [ -f /etc/NIXOS ]; then
        echo "nixos"
        return
    fi
    
    # Alpine Linux MUST be checked first
    # Alpine always uses OpenRC, even in containers where PID 1 might be different
    if [ -f /etc/alpine-release ]; then
        if command -v rc-service >/dev/null 2>&1 || [ -f /sbin/openrc-run ]; then
            echo "openrc"
            return
        fi
    fi
    
    # Get PID 1 process for other detection
    local pid1_process=$(ps -p 1 -o comm= 2>/dev/null | tr -d ' ')
    
    # If PID 1 is systemd, use systemd
    if [ "$pid1_process" = "systemd" ] || [ -d /run/systemd/system ]; then
        if command -v systemctl >/dev/null 2>&1; then
            # Additional verification that systemd is actually functioning
            if systemctl list-units >/dev/null 2>&1; then
                echo "systemd"
                return
            fi
        fi
    fi
    
    # Check for Gentoo OpenRC (PID 1 is openrc-init)
    if [ "$pid1_process" = "openrc-init" ]; then
        if command -v rc-service >/dev/null 2>&1; then
            echo "openrc"
            return
        fi
    fi
    
    # Check for other OpenRC systems (not Alpine, already handled)
    # Some systems use traditional init with OpenRC
    if [ "$pid1_process" = "init" ] && [ ! -f /etc/alpine-release ]; then
        # Check if OpenRC is actually managing services
        if [ -d /run/openrc ] && command -v rc-service >/dev/null 2>&1; then
            echo "openrc"
            return
        fi
        # Check for OpenRC files
        if [ -f /sbin/openrc ] && command -v rc-service >/dev/null 2>&1; then
            echo "openrc"
            return
        fi
    fi
    
    # Check for OpenWrt's procd
    if command -v uci >/dev/null 2>&1 && [ -f /etc/rc.common ]; then
        echo "procd"
        return
    fi
    
    # Check for macOS launchd
    if [ "$os_name" = "darwin" ] && command -v launchctl >/dev/null 2>&1; then
        echo "launchd"
        return
    fi
    
    # Fallback: if systemctl exists and appears functional, assume systemd
    if command -v systemctl >/dev/null 2>&1; then
        if systemctl list-units >/dev/null 2>&1; then
            echo "systemd"
            return
        fi
    fi
    
    # Last resort: check for OpenRC without other indicators
    if command -v rc-service >/dev/null 2>&1 && [ -d /etc/init.d ]; then
        echo "openrc"
        return
    fi

    # check for Upstart (CentOS 6)
    if command -v initctl >/dev/null 2>&1 && [ -d /etc/init ]; then
        echo "upstart"
        return
    fi
    
    echo "unknown"
}

init_system=$(detect_init_system)
if [ "$user_service" = true ]; then
    init_system="systemd-user"
fi
log_info "Detected init system: ${GREEN}$init_system${NC}"

# Handle each init system
if [ "$init_system" = "nixos" ]; then
    log_warning "NixOS detected. System services must be configured declaratively."
    log_info "Please add the following to your NixOS configuration:"
    echo ""
    echo -e "${CYAN}systemd.services.${service_name} = {${NC}"
    echo -e "${CYAN}  description = \"Komari Agent Service\";${NC}"
    echo -e "${CYAN}  after = [ \"network.target\" ];${NC}"
    echo -e "${CYAN}  wantedBy = [ \"multi-user.target\" ];${NC}"
    echo -e "${CYAN}  serviceConfig = {${NC}"
    echo -e "${CYAN}    Type = \"simple\";${NC}"
    echo -e "${CYAN}    ExecStart = \"${komari_agent_path} ${komari_args}\";${NC}"
    echo -e "${CYAN}    WorkingDirectory = \"${target_dir}\";${NC}"
    echo -e "${CYAN}    Restart = \"always\";${NC}"
    echo -e "${CYAN}    User = \"${service_user}\";${NC}"
    echo -e "${CYAN}  };${NC}"
    echo -e "${CYAN}};${NC}"
    echo ""
    log_info "Then run: sudo nixos-rebuild switch"
    log_warning "Service not started automatically on NixOS. Please rebuild your configuration."
elif [ "$init_system" = "openrc" ]; then
    # OpenRC service configuration
    log_info "Using OpenRC for service management"
    service_file="/etc/init.d/${service_name}"
    cat > "$service_file" << EOF
#!/sbin/openrc-run

name="Komari Agent Service"
description="Komari monitoring agent"
command="${komari_agent_path}"
command_args="${komari_args}"
command_user="${service_user}"
directory="${target_dir}"
pidfile="/run/${service_name}.pid"
retry="SIGTERM/30"
supervisor=supervise-daemon

depend() {
    need net
    after network
}
EOF

    # Set permissions and enable service
    chmod +x "$service_file"
    rc-update add ${service_name} default
    rc-service ${service_name} start
    log_success "OpenRC service configured and started"
elif [ "$init_system" = "systemd-user" ]; then
    log_info "Using systemd user service management"
    service_dir="${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user"
    service_file="${service_dir}/${service_name}.service"
    mkdir -p "$service_dir"
    cat > "$service_file" << EOF
[Unit]
Description=Komari Agent Service
After=network.target

[Service]
Type=simple
ExecStart=${komari_agent_path} ${komari_args}
WorkingDirectory=${target_dir}
Restart=always

[Install]
WantedBy=default.target
EOF
    systemctl --user daemon-reload
    systemctl --user enable --now "${service_name}.service"
    log_success "Systemd user service configured and started"
elif [ "$init_system" = "systemd" ]; then
    # Systemd service configuration
    log_info "Using systemd for service management"
    service_file="/etc/systemd/system/${service_name}.service"
    cat > "$service_file" << EOF
[Unit]
Description=Komari Agent Service
After=network.target

[Service]
Type=simple
ExecStart=${komari_agent_path} ${komari_args}
WorkingDirectory=${target_dir}
Restart=always
User=${service_user}

[Install]
WantedBy=multi-user.target
EOF

    # Reload systemd and start service
    systemctl daemon-reload
    systemctl enable ${service_name}.service
    systemctl start ${service_name}.service
    log_success "Systemd service configured and started"
elif [ "$init_system" = "procd" ]; then
    # procd service configuration (OpenWrt)
    log_info "Using procd for service management"
    service_file="/etc/init.d/${service_name}"
    cat > "$service_file" << EOF
#!/bin/sh /etc/rc.common

START=99
STOP=10

USE_PROCD=1

PROG="${komari_agent_path}"
ARGS="${komari_args}"

start_service() {
    procd_open_instance
    # 参数逐个追加, 避免整串拼接可能导致的引号/转义问题
    procd_set_param command "\$PROG"
    # shellcheck disable=SC2086
    procd_append_param command \$ARGS
    procd_set_param respawn
    procd_set_param stdout 1
    procd_set_param stderr 1
    procd_set_param user ${service_user}
    procd_close_instance
}

# 移除 killall 版 stop_service:
# USE_PROCD=1 时 rc.common 默认 stop 会通过 procd 正确终止实例,
# 按进程名 killall 反而可能误杀同名进程, 且无法阻止 respawn.

reload_service() {
    stop
    start
}
EOF

    # Set permissions and enable service
    chmod +x "$service_file"
    /etc/init.d/${service_name} enable
    /etc/init.d/${service_name} start
    log_success "procd service configured and started"
elif [ "$init_system" = "launchd" ]; then
    # macOS launchd service configuration
    log_info "Using launchd for service management"
    
    # [[ =~ ]] -> case (POSIX); 判定用户级还是系统级安装
    is_user_install=false
    case "$target_dir" in
        /Users/*) is_user_install=true ;;
    esac
    [ "$EUID" -ne 0 ] && is_user_install=true
    
    if [ "$is_user_install" = true ]; then
        # User-level service (LaunchAgent)
        plist_dir="$HOME/Library/LaunchAgents"
        plist_file="$plist_dir/com.komari.${service_name}.plist"
        log_info "Installing as user-level service (LaunchAgent)"
        mkdir -p "$plist_dir"
        service_user="$(whoami)"
        log_dir="$HOME/Library/Logs"
    else
        # System-level service (LaunchDaemon)
        plist_dir="/Library/LaunchDaemons"
        plist_file="$plist_dir/com.komari.${service_name}.plist"
        log_info "Installing as system-level service (LaunchDaemon)"
        log_dir="/var/log"
    fi
    
    # Create the launchd plist file
    cat > "$plist_file" << EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key>
    <string>com.komari.${service_name}</string>
    <key>ProgramArguments</key>
    <array>
        <string>${komari_agent_path}</string>
EOF
    
    # Add program arguments if provided
    if [ -n "$komari_args" ]; then
        echo "$komari_args" | xargs -n1 printf "        <string>%s</string>\n" >> "$plist_file"
    fi
    
    cat >> "$plist_file" << EOF
    </array>
    <key>WorkingDirectory</key>
    <string>${target_dir}</string>
    <key>RunAtLoad</key>
    <true/>
    <key>KeepAlive</key>
    <true/>
    <key>UserName</key>
    <string>${service_user}</string>
    <key>StandardOutPath</key>
    <string>${log_dir}/${service_name}.log</string>
    <key>StandardErrorPath</key>
    <string>${log_dir}/${service_name}.log</string>
</dict>
</plist>
EOF
    
    # Load and start the service
    if [ "$is_user_install" = true ]; then
        # User-level service
        if launchctl bootstrap gui/$(id -u) "$plist_file"; then
            log_success "User-level launchd service configured and started"
        else
            log_error "Failed to load user-level launchd service"
            exit 1
        fi
    else
        # System-level service
        if launchctl bootstrap system "$plist_file"; then
            log_success "System-level launchd service configured and started"
        else
            log_error "Failed to load system-level launchd service"
            exit 1
        fi
    fi
elif [ "$init_system" = "upstart" ]; then
    # Upstart service configuration
    log_info "Using upstart for service management"
    service_file="/etc/init/${service_name}.conf"
    cat > "$service_file" << EOF
# KOMARI Agent
description "Komari Agent Service"

chdir ${target_dir}
start on filesystem or runlevel [2345]
stop on runlevel [!2345]

respawn
respawn limit 10 5
umask 022

console none

setuid ${service_user}

pre-start script
    test -x ${komari_agent_path} || { stop; exit 0; }
end script

# Start
script
    exec ${komari_agent_path} ${komari_args}
end script
EOF
    # enable Upstart unit
    initctl reload-configuration
    initctl start ${service_name}
    log_success "Upstart service configured and started"
else
    log_error "Unsupported or unknown init system detected: $init_system"
    log_error "Supported init systems: systemd, openrc, procd, launchd"
    exit 1
fi

echo ""
echo -e "${WHITE}===========================================${NC}"
if [ -f /etc/NIXOS ]; then
    log_success "Komari-agent binary installed!"
    log_warning "NixOS requires declarative service configuration."
    log_info "Please add the service configuration to your NixOS config and rebuild."
else
    log_success "Komari-agent installation completed!"
fi
log_config "Service: ${GREEN}$service_name${NC}"
log_config "Arguments: ${GREEN}$komari_args${NC}"
echo -e "${WHITE}===========================================${NC}"


