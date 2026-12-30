#!/bin/sh
set -eu

CDPATH= cd -- "$(dirname -- "$0")"
config="$(pwd -P)/config.yaml"
label=com.wecom-agent-dock.agent
if [ ! -t 0 ] || [ ! -t 1 ]; then
    printf '%s\n' '请双击 autostart.command，或在终端使用 scripts/install-autostart.sh。' >&2
    exit 1
fi
printf '目标配置 %s\n登录任务 %s\n' "$config" "$label"
printf '%s\n' '1  安装登录自启并立即启动。请先在前台完成管理员配对或配置，再按 Ctrl+C 停止前台程序。' \
    '2  移除登录自启并停止对应的后台实例。以上操作可能中断正在执行的任务。'
printf '输入 1 或 2，直接回车取消。'
IFS= read -r choice || exit 0
status=0
case "$choice" in
    1)
        if [ ! -f "$config" ] || [ ! -x ./wecom-agent-dock ] || [ ! -f ./scripts/run.sh ]; then
            printf '%s\n' '缺少配置或启动文件，请完整解压发行包并双击 start.command 完成首次设置。' >&2
            status=1
        else
            /bin/sh ./scripts/install-autostart.sh --config "$config" --label "$label" --start-now || status=$?
            if [ "$status" -eq 0 ]; then
                ./wecom-agent-dock manage -wait-ready || status=$?
            fi
        fi
        ;;
    2) /bin/sh ./scripts/install-autostart.sh --config "$config" --label "$label" --uninstall || status=$? ;;
    *) exit 0 ;;
esac
if [ "${1:-}" != "--no-pause" ]; then
    printf '按回车键退出。'
    IFS= read -r answer || :
fi
exit "$status"
