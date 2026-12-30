#!/bin/sh
set -eu

usage() {
    printf '%s\n' 'usage: sh scripts/run.sh [--config <path>] [config.yaml]' >&2
}

SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)
ROOT_DIR=$(CDPATH= cd -- "$SCRIPT_DIR/.." && pwd -P)

resolve_path() {
    rp_raw=$1
    rp_base=$2
    if [ -z "$rp_raw" ]; then
        return 1
    fi
    case "$rp_raw" in
        '~')
            [ -n "${HOME:-}" ] || return 1
            rp_raw=$HOME
            ;;
        '~/'*)
            [ -n "${HOME:-}" ] || return 1
            rp_rest=${rp_raw#?}
            rp_raw="$HOME$rp_rest"
            ;;
    esac
    case "$rp_raw" in
        /*) rp_combined=$rp_raw ;;
        *)  rp_combined="$rp_base/$rp_raw" ;;
    esac
    while [ "$rp_combined" != "/" ]; do
        case "$rp_combined" in
            */) rp_combined=${rp_combined%/} ;;
            *)  break ;;
        esac
    done
    if [ -d "$rp_combined" ]; then
        CDPATH= cd -- "$rp_combined" 2>/dev/null && pwd -P
        return $?
    fi
    rp_dir=$(dirname -- "$rp_combined")
    rp_name=$(basename -- "$rp_combined")
    if [ -d "$rp_dir" ]; then
        rp_phys=$(CDPATH= cd -- "$rp_dir" 2>/dev/null && pwd -P) || return 1
        if [ "$rp_phys" = "/" ]; then
            printf '/%s\n' "$rp_name"
        else
            printf '%s/%s\n' "$rp_phys" "$rp_name"
        fi
        return 0
    fi
    RP_IN=$rp_combined awk 'BEGIN {
        p = ENVIRON["RP_IN"]
        n = split(p, parts, "/")
        out_n = 0
        for (i = 1; i <= n; i++) {
            seg = parts[i]
            if (seg == "" || seg == ".") continue
            if (seg == "..") {
                if (out_n > 0) out_n--
                continue
            }
            out[++out_n] = seg
        }
        if (out_n == 0) {
            print "/"
            exit
        }
        res = ""
        for (i = 1; i <= out_n; i++) res = res "/" out[i]
        print res
        exit
    }'
}

CONFIG_ARG=""
CONFIG_SET=0
while [ "$#" -gt 0 ]; do
    case "$1" in
        -h|--help)
            usage
            exit 0
            ;;
        --config)
            if [ "$#" -lt 2 ] || [ -z "$2" ]; then
                printf '%s\n' '错误：--config 需要提供配置文件路径。' >&2
                usage
                exit 2
            fi
            if [ "$CONFIG_SET" -ne 0 ]; then
                printf '%s\n' '错误：重复指定了配置文件路径。' >&2
                usage
                exit 2
            fi
            CONFIG_ARG=$2
            CONFIG_SET=1
            shift 2
            ;;
        --config=*)
            cfg_val=${1#--config=}
            if [ -z "$cfg_val" ]; then
                printf '%s\n' '错误：--config 参数值不能为空。' >&2
                usage
                exit 2
            fi
            if [ "$CONFIG_SET" -ne 0 ]; then
                printf '%s\n' '错误：重复指定了配置文件路径。' >&2
                usage
                exit 2
            fi
            CONFIG_ARG=$cfg_val
            CONFIG_SET=1
            shift
            ;;
        -*)
            printf '错误：不支持的参数：%s\n' "$1" >&2
            usage
            exit 2
            ;;
        *)
            if [ "$CONFIG_SET" -ne 0 ]; then
                usage
                exit 2
            fi
            CONFIG_ARG=$1
            CONFIG_SET=1
            shift
            ;;
    esac
done

if [ "$CONFIG_SET" -eq 0 ]; then
    CONFIG_ARG=${WECOM_AGENT_DOCK_CONFIG:-./config.yaml}
fi

RESOLVED_CONFIG=$(resolve_path "$CONFIG_ARG" "$ROOT_DIR") || {
    printf '错误：无法解析配置路径：%s\n' "$CONFIG_ARG" >&2
    exit 1
}

cd "$ROOT_DIR"
if [ ! -f "$RESOLVED_CONFIG" ]; then
    printf '未找到配置文件 %s。请先在终端执行 ./wecom-agent-dock setup -config "%s"。\n' "$RESOLVED_CONFIG" "$RESOLVED_CONFIG" >&2
    exit 1
fi
if [ ! -x "$ROOT_DIR/wecom-agent-dock" ]; then
    if [ -f "$ROOT_DIR/scripts/build.sh" ]; then
        sh "$ROOT_DIR/scripts/build.sh" build
    else
        printf '%s\n' 'Cannot run ./wecom-agent-dock. Check executable permissions.' >&2
        exit 1
    fi
fi
exec "$ROOT_DIR/wecom-agent-dock" run -config "$RESOLVED_CONFIG"
