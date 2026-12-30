#!/bin/sh
set -eu
CDPATH= cd -- "$(dirname -- "$0")"
root=$(pwd -P)
label=com.wecom-agent-dock.agent
plist="$HOME/Library/LaunchAgents/$label.plist"
field() { /usr/libexec/PlistBuddy -c "Print :$1" "$plist" 2>/dev/null; }
owned() {
    [ ! -L "$plist" ] &&
    [ "$(field Label)" = "$label" ] &&
    [ "$(field WorkingDirectory)" = "$root" ] &&
    ! field Program >/dev/null &&
    [ "$(field ProgramArguments:0)" = /bin/sh ] &&
    [ "$(field ProgramArguments:1)" = "$root/scripts/run.sh" ] &&
    [ "$(field ProgramArguments:2)" = --config ] &&
    [ "$(field ProgramArguments:3)" = "$root/config.yaml" ] &&
    ! field ProgramArguments:4 >/dev/null
}
case "$*" in
    --inspect)
        if [ ! -f "$plist" ]; then echo off
        elif owned; then echo owned
        else echo foreign
        fi
        exit 0
        ;;
    --resume)
        owned || exit 1
        uid=$(id -u)
        if /bin/launchctl print "gui/$uid/$label" >/dev/null 2>&1; then
            /bin/launchctl bootout "gui/$uid/$label" >/dev/null 2>&1 || true
        fi
        /bin/launchctl enable "gui/$uid/$label" >/dev/null 2>&1 || true
        exec /bin/launchctl bootstrap "gui/$uid" "$plist"
        ;;
esac
if [ ! -x ./wecom-agent-dock ]; then
    printf '%s\n' '请完整解压对应芯片的 macOS 发行包。' >&2
    exit 1
fi
exec ./wecom-agent-dock manage
