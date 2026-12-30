#!/bin/sh
set -eu

CDPATH= cd -- "$(dirname -- "$0")"
config="$(pwd -P)/config.yaml"
label=com.wecom-agent-dock.agent
if [ ! -t 0 ] || [ ! -t 1 ]; then
    printf '%s\n' '请双击 stop.command，或在终端使用 scripts/stop.sh。' >&2
    exit 1
fi
printf '目标配置 %s\n登录任务 %s\n' "$config" "$label"
printf '%s\n' '停止会中断正在执行和排队的任务，登录自启设置保留。'
printf '确认停止请输入 Y，直接回车取消。'
IFS= read -r choice || exit 0
case "$choice" in
    Y|y) ;;
    *) exit 0 ;;
esac
status=0
/bin/sh ./scripts/stop.sh --config "$config" --label "$label" || status=$?
printf '按回车键退出。'
IFS= read -r answer || :
exit "$status"
