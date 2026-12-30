#!/bin/sh
set -eu

CDPATH= cd -- "$(dirname -- "$0")"
root=$(pwd -P)
config="$root/config.yaml"
start_mode=0
no_pause=0
for arg in "$@"; do
    case "$arg" in
        --start) start_mode=1 ;;
        --no-pause) no_pause=1 ;;
    esac
done
status=0
if [ -f "$config" ]; then
    printf '已有配置 %s，未覆盖。\n' "$config"
elif [ ! -t 0 ] || [ ! -t 1 ]; then
    printf '%s\n' '请在终端运行 ./wecom-agent-dock setup，或双击 setup.command。' >&2
    exit 1
elif [ -e "$config" ] || [ -L "$config" ]; then
    printf '配置路径 %s 不是有效文件，未覆盖。\n' "$config" >&2
    status=1
elif [ ! -x "$root/wecom-agent-dock" ]; then
    printf '%s\n' '找不到可执行的 wecom-agent-dock。请完整解压对应芯片的 macOS 发行包。' >&2
    status=1
else
    if [ "$start_mode" -eq 1 ]; then
        printf '%s\n' '首次启动。向导保存后将自动检查配置并启动，请保持窗口打开。'
    fi
    "$root/wecom-agent-dock" setup -config "$config" || status=$?
    if [ "$status" -eq 0 ] && [ ! -f "$config" ]; then
        printf '%s\n' '未生成配置，已停止。' >&2
        status=1
    fi
fi
if [ "$status" -eq 0 ] && [ "$start_mode" -eq 1 ]; then
    if [ ! -x "$root/wecom-agent-dock" ] || [ ! -f "$root/scripts/run.sh" ]; then
        printf '%s\n' '启动文件缺失或不可执行，请完整解压对应芯片的 macOS 发行包。' >&2
        status=1
    elif "$root/wecom-agent-dock" check -config "$config"; then
        printf '%s\n' '正在启动 wecom-agent-dock，请保持窗口打开，按 Ctrl+C 停止。'
        exec /bin/sh ./scripts/run.sh --config "$config"
    else
        status=$?
    fi
elif [ "$status" -eq 0 ]; then
    printf '%s\n' '双击同目录的 start.command 检查配置并启动。' \
        '日常查看状态与修改设置可双击 manage.cmd / manage.command。' \
        '如需查看或修改配置，请在程序目录打开终端。' \
        '查看设置  ./wecom-agent-dock config show -config ./config.yaml' \
        '重新设置  ./wecom-agent-dock configure -config ./config.yaml'
fi
if [ "$no_pause" -eq 0 ] && [ -t 0 ] && [ -t 1 ]; then
    printf '按回车键退出。'
    IFS= read -r answer || :
fi
exit "$status"
