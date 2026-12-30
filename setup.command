#!/bin/sh
set -eu

CDPATH= cd -- "$(dirname -- "$0")"
root=$(pwd -P)
config="$root/config.yaml"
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
    "$root/wecom-agent-dock" setup -config "$config" || status=$?
    if [ "$status" -eq 0 ] && [ ! -f "$config" ]; then
        printf '%s\n' '未生成配置，已停止。' >&2
        status=1
    fi
fi
if [ "$status" -eq 0 ]; then
    printf '%s\n' '在发行目录打开终端，选择要执行的命令。' \
        '查看设置  ./wecom-agent-dock config show -config ./config.yaml' \
        '重新设置  ./wecom-agent-dock configure -config ./config.yaml' \
        '检查启动  ./wecom-agent-dock check -config ./config.yaml && sh scripts/run.sh --config ./config.yaml'
fi
if [ -t 0 ] && [ -t 1 ]; then
    printf '按回车键退出。'
    IFS= read -r answer || :
fi
exit "$status"
