#!/bin/sh
set -eu

usage() {
    printf '%s\n' 'usage: sh scripts/stop.sh [--config <path>] [--label <launchd-label>] [--timeout <seconds>] [--force]' >&2
}

SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)
ROOT_DIR=$(CDPATH= cd -- "$SCRIPT_DIR/.." && pwd -P)
EXPECTED_RUN_SCRIPT="$ROOT_DIR/scripts/run.sh"
EXPECTED_BIN="$ROOT_DIR/wecom-agent-dock"

has_ctrl_chars() {
    HC_IN=$1 awk 'BEGIN {
        s = ENVIRON["HC_IN"]
        if (index(s, "\n") > 0 || index(s, "\r") > 0) exit 0
        exit 1
    }'
}

trim_ws() {
    TW_IN=$1 awk 'BEGIN {
        s = ENVIRON["TW_IN"]
        gsub(/\r/, "", s)
        sub(/^[ \t]+/, "", s)
        sub(/[ \t]+$/, "", s)
        printf "%s", s
        exit
    }'
}

validate_label() {
    VL_IN=$1 awk 'BEGIN {
        s = ENVIRON["VL_IN"]
        if (s == "" || index(s, "..") > 0) exit 1
        if (s !~ /^[A-Za-z0-9][A-Za-z0-9._-]*$/) exit 1
        exit 0
    }'
}

resolve_path() {
    rp_raw=$1
    rp_base=$2
    if [ -z "$rp_raw" ] || has_ctrl_chars "$rp_raw"; then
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

# Strictly parse top-level data_dir from YAML config.
# Fails on missing, empty, duplicate, malformed, or unresolved ${ENV} values.
parse_data_dir_raw() {
    awk '
    function expand_env(str,    out, pos, rest, close_idx, name, val) {
        out = ""
        while ((pos = index(str, "${")) > 0) {
            out = out substr(str, 1, pos - 1)
            rest = substr(str, pos + 2)
            close_idx = index(rest, "}")
            if (close_idx == 0) return ""
            name = substr(rest, 1, close_idx - 1)
            if (name !~ /^[A-Za-z_][A-Za-z0-9_]*$/) return ""
            if (!(name in ENVIRON) || ENVIRON[name] == "") return ""
            val = ENVIRON[name]
            if (index(val, "\n") > 0 || index(val, "\r") > 0) return ""
            out = out val
            str = substr(rest, close_idx + 1)
        }
        return out str
    }
    function parse_yaml_scalar(raw,    s, q, i, n, ch, nxt, out, rest) {
        sub(/^[ \t]+/, "", raw)
        sub(/[ \t]+$/, "", raw)
        if (raw == "" || raw ~ /^[][|>&*{}]/) return ""
        q = substr(raw, 1, 1)
        if (q == "\"" || q == "\047") {
            n = length(raw)
            out = ""
            i = 2
            while (i <= n) {
                ch = substr(raw, i, 1)
                if (q == "\"") {
                    if (ch == "\\") {
                        if (i == n) return ""
                        nxt = substr(raw, i + 1, 1)
                        if (nxt == "\\" || nxt == "\"") {
                            out = out nxt
                        } else if (nxt == "n" || nxt == "r") {
                            return ""
                        } else {
                            out = out "\\" nxt
                        }
                        i += 2
                        continue
                    }
                    if (ch == "\"") {
                        rest = substr(raw, i + 1)
                        sub(/^[ \t]+/, "", rest)
                        if (rest != "" && substr(rest, 1, 1) != "#") return ""
                        return out
                    }
                } else {
                    if (ch == "\047") {
                        if (i < n && substr(raw, i + 1, 1) == "\047") {
                            out = out "\047"
                            i += 2
                            continue
                        }
                        rest = substr(raw, i + 1)
                        sub(/^[ \t]+/, "", rest)
                        if (rest != "" && substr(rest, 1, 1) != "#") return ""
                        return out
                    }
                }
                out = out ch
                i++
            }
            return ""
        }
        # Unquoted scalar: strip inline comment preceded by whitespace.
        s = raw
        sub(/[ \t]+#.*$/, "", s)
        sub(/[ \t]+$/, "", s)
        if (substr(s, 1, 1) == "#") return ""
        if (s == "~" || s == "null" || s == "NULL" || s == "Null") return ""
        return s
    }
    {
        line = $0
        sub(/\r$/, "", line)
        if (NR == 1) sub(/^\357\273\277/, "", line)
        if (line ~ /^data_dir[ \t]*:/) {
            found++
            if (found > 1) {
                bad = 1
                exit 2
            }
            sub(/^data_dir[ \t]*:/, "", line)
            val = parse_yaml_scalar(line)
            if (val == "") {
                bad = 1
                exit 3
            }
            if (index(val, "${") > 0) {
                val = expand_env(val)
                if (val == "") {
                    bad = 1
                    exit 4
                }
            }
            result = val
        }
    }
    END {
        if (bad || found != 1 || result == "") exit 1
        printf "%s\n", result
    }' "$1"
}

# Parse XML plist (converting binary plist via plutil when available) into key=value lines.
parse_plist_xml() {
    px_file=$1
    if command -v plutil >/dev/null 2>&1; then
        plutil -convert xml1 -o - -- "$px_file" 2>/dev/null || return 1
    else
        cat -- "$px_file" 2>/dev/null || return 1
    fi | awk '
    function xml_unescape(s) {
        gsub(/&apos;/, "\047", s)
        gsub(/&#39;/, "\047", s)
        gsub(/&quot;/, "\"", s)
        gsub(/&gt;/, ">", s)
        gsub(/&lt;/, "<", s)
        gsub(/&amp;/, "\\&", s)
        return s
    }
    {
        gsub(/\r/, "", $0)
        doc = doc $0 "\n"
    }
    END {
        if (index(doc, "<plist") == 0) {
            print "STATUS=INVALID"
            exit
        }
        dict_depth = 0
        array_depth = 0
        saw_dict = 0
        in_env = 0
        in_args = 0
        top_key = ""
        env_key = ""
        cur_text_tag = ""
        text_buf = ""
        argc = 0
        label = ""
        workdir = ""
        program = ""
        env_cfg = ""
        invalid = 0

        rest = doc
        while (length(rest) > 0) {
            lt = index(rest, "<")
            if (lt == 0) break
            if (lt > 1) {
                chunk = substr(rest, 1, lt - 1)
                if (cur_text_tag != "") text_buf = text_buf chunk
            }
            rest = substr(rest, lt)
            if (substr(rest, 1, 4) == "<!--") {
                ce = index(rest, "-->")
                if (ce == 0) { invalid = 1; break }
                rest = substr(rest, ce + 3)
                continue
            }
            gt = index(rest, ">")
            if (gt == 0) { invalid = 1; break }
            tag = substr(rest, 2, gt - 2)
            rest = substr(rest, gt + 1)

            if (substr(tag, 1, 1) == "?" || substr(tag, 1, 1) == "!") continue

            # Normalize tag name (strip attributes/whitespace).
            tname = tag
            sub(/^[ \t\n]+/, "", tname)
            sub(/[ \t\n]+$/, "", tname)
            self_close = 0
            if (substr(tname, length(tname), 1) == "/") {
                self_close = 1
                tname = substr(tname, 1, length(tname) - 1)
                sub(/[ \t\n]+$/, "", tname)
            }
            sub(/[ \t\n].*$/, "", tname)

            if (tname == "plist" || tname == "/plist") continue

            if (tname == "dict") {
                if (!self_close) {
                    dict_depth++
                    saw_dict = 1
                    if (dict_depth == 2 && top_key == "EnvironmentVariables") {
                        in_env = 1
                    }
                } else {
                    if (dict_depth == 1) top_key = ""
                }
            } else if (tname == "/dict") {
                if (dict_depth == 2 && in_env) {
                    in_env = 0
                    env_key = ""
                }
                dict_depth--
                if (dict_depth < 0) { invalid = 1; break }
                if (dict_depth == 1) top_key = ""
            } else if (tname == "array") {
                if (!self_close) {
                    array_depth++
                    if (dict_depth == 1 && array_depth == 1 && top_key == "ProgramArguments") {
                        in_args = 1
                    }
                } else {
                    if (dict_depth == 1 && array_depth == 0) top_key = ""
                }
            } else if (tname == "/array") {
                if (in_args && array_depth == 1) {
                    in_args = 0
                    top_key = ""
                }
                array_depth--
                if (array_depth < 0) { invalid = 1; break }
                if (dict_depth == 1 && array_depth == 0) top_key = ""
            } else if (tname == "key" || tname == "string") {
                if (self_close) {
                    val = ""
                    if (tname == "string") {
                        if (in_args && array_depth == 1) {
                            args[++argc] = val
                        } else if (dict_depth == 2 && array_depth == 0 && in_env) {
                            if (env_key == "WECOM_AGENT_DOCK_CONFIG") env_cfg = val
                            env_key = ""
                        } else if (dict_depth == 1 && array_depth == 0) {
                            if (top_key == "Label") label = val
                            else if (top_key == "WorkingDirectory") workdir = val
                            else if (top_key == "Program") program = val
                            top_key = ""
                        }
                    }
                } else {
                    cur_text_tag = tname
                    text_buf = ""
                }
            } else if (tname == "/key" || tname == "/string") {
                expected = substr(tname, 2)
                if (cur_text_tag != expected) { invalid = 1; break }
                val = xml_unescape(text_buf)
                if (index(val, "\n") > 0 || index(val, "\r") > 0) { invalid = 1; break }
                cur_text_tag = ""
                text_buf = ""
                if (expected == "key") {
                    if (dict_depth == 1 && array_depth == 0) top_key = val
                    else if (dict_depth == 2 && array_depth == 0 && in_env) env_key = val
                } else {
                    if (in_args && array_depth == 1) {
                        args[++argc] = val
                    } else if (dict_depth == 2 && array_depth == 0 && in_env) {
                        if (env_key == "WECOM_AGENT_DOCK_CONFIG") env_cfg = val
                        env_key = ""
                    } else if (dict_depth == 1 && array_depth == 0) {
                        if (top_key == "Label") label = val
                        else if (top_key == "WorkingDirectory") workdir = val
                        else if (top_key == "Program") program = val
                        top_key = ""
                    }
                }
            } else if (self_close || substr(tname, 1, 1) == "/") {
                if (dict_depth == 1 && array_depth == 0 && top_key != "") {
                    top_key = ""
                } else if (dict_depth == 2 && array_depth == 0 && in_env && env_key != "") {
                    env_key = ""
                }
            }
        }

        if (invalid || !saw_dict || dict_depth != 0 || array_depth != 0 || in_args || cur_text_tag != "") {
            print "STATUS=INVALID"
            exit
        }
        print "STATUS=OK"
        print "LABEL=" label
        print "WORKDIR=" workdir
        print "PROGRAM=" program
        print "ENV_CFG=" env_cfg
        print "ARGC=" argc
        for (i = 1; i <= argc; i++) {
            print "ARG_" i "=" args[i]
        }
    }'
}

# Sets OWN_STATUS (Owned|Foreign|Unknown) and OWN_REASON.
inspect_plist_ownership() {
    ipo_file=$1
    OWN_STATUS="Unknown"
    OWN_REASON=""

    ipo_parsed=$(parse_plist_xml "$ipo_file") || {
        OWN_STATUS="Unknown"
        OWN_REASON="无法读取或解析 plist 文件"
        return 0
    }

    ipo_status=""
    ipo_label=""
    ipo_workdir=""
    ipo_program=""
    ipo_env_cfg=""
    ipo_argc=0
    ipo_arg1=""
    ipo_arg2=""
    ipo_arg3=""
    ipo_arg4=""
    ipo_arg5=""

    while IFS= read -r ipo_line; do
        case "$ipo_line" in
            STATUS=*)  ipo_status=${ipo_line#STATUS=} ;;
            LABEL=*)   ipo_label=${ipo_line#LABEL=} ;;
            WORKDIR=*) ipo_workdir=${ipo_line#WORKDIR=} ;;
            PROGRAM=*) ipo_program=${ipo_line#PROGRAM=} ;;
            ENV_CFG=*) ipo_env_cfg=${ipo_line#ENV_CFG=} ;;
            ARGC=*)    ipo_argc=${ipo_line#ARGC=} ;;
            ARG_1=*)   ipo_arg1=${ipo_line#ARG_1=} ;;
            ARG_2=*)   ipo_arg2=${ipo_line#ARG_2=} ;;
            ARG_3=*)   ipo_arg3=${ipo_line#ARG_3=} ;;
            ARG_4=*)   ipo_arg4=${ipo_line#ARG_4=} ;;
            ARG_5=*)   ipo_arg5=${ipo_line#ARG_5=} ;;
        esac
    done <<EOF
$ipo_parsed
EOF

    if [ "$ipo_status" != "OK" ]; then
        OWN_STATUS="Unknown"
        OWN_REASON="plist XML 格式无效或无法解析"
        return 0
    fi
    if [ -z "$ipo_label" ]; then
        OWN_STATUS="Unknown"
        OWN_REASON="plist 缺少 Label 字段"
        return 0
    fi
    if [ "$ipo_label" != "$LABEL" ]; then
        OWN_STATUS="Foreign"
        OWN_REASON="plist Label 为 $ipo_label，与目标 $LABEL 不一致"
        return 0
    fi
    if [ -n "$ipo_program" ]; then
        OWN_STATUS="Foreign"
        OWN_REASON="plist 使用非预期 Program 字段: $ipo_program"
        return 0
    fi

    ipo_norm_wd=""
    if [ -n "$ipo_workdir" ]; then
        ipo_norm_wd=$(resolve_path "$ipo_workdir" "/") || {
            OWN_STATUS="Unknown"
            OWN_REASON="plist WorkingDirectory 无法规范化: $ipo_workdir"
            return 0
        }
        if [ "$ipo_norm_wd" != "$ROOT_DIR" ]; then
            OWN_STATUS="Foreign"
            OWN_REASON="WorkingDirectory 指向其他目录: $ipo_norm_wd"
            return 0
        fi
    fi

    if [ "$ipo_argc" -lt 1 ] || [ -z "$ipo_arg1" ]; then
        OWN_STATUS="Unknown"
        OWN_REASON="plist 缺少 ProgramArguments"
        return 0
    fi

    ipo_arg1_base=$(basename -- "$ipo_arg1")

    # Form 1: /bin/sh <ROOT_DIR>/scripts/run.sh [--config <path> | <path>]
    if [ "$ipo_arg1_base" = "sh" ]; then
        if [ "$ipo_argc" -lt 2 ] || [ -z "$ipo_arg2" ]; then
            OWN_STATUS="Unknown"
            OWN_REASON="sh 启动命令缺少脚本路径"
            return 0
        fi
        case "$ipo_arg2" in
            /*) ipo_script=$(resolve_path "$ipo_arg2" "/") || { OWN_STATUS="Unknown"; OWN_REASON="脚本路径无法规范化"; return 0; } ;;
            *)
                if [ -z "$ipo_norm_wd" ]; then
                    OWN_STATUS="Unknown"
                    OWN_REASON="相对脚本路径缺少 WorkingDirectory"
                    return 0
                fi
                ipo_script=$(resolve_path "$ipo_arg2" "$ipo_norm_wd") || { OWN_STATUS="Unknown"; OWN_REASON="脚本路径无法规范化"; return 0; }
                ;;
        esac
        if [ "$ipo_script" != "$EXPECTED_RUN_SCRIPT" ]; then
            OWN_STATUS="Foreign"
            OWN_REASON="启动脚本指向其他目标: $ipo_script"
            return 0
        fi

        ipo_cfg_raw=""
        if [ "$ipo_argc" -eq 2 ]; then
            if [ -n "$ipo_env_cfg" ]; then
                ipo_cfg_raw=$ipo_env_cfg
            else
                ipo_cfg_raw="./config.yaml"
            fi
        elif [ "$ipo_argc" -eq 3 ]; then
            case "$ipo_arg3" in
                --config=*) ipo_cfg_raw=${ipo_arg3#--config=} ;;
                -*)         OWN_STATUS="Unknown"; OWN_REASON="run.sh 包含未识别参数: $ipo_arg3"; return 0 ;;
                *)          ipo_cfg_raw=$ipo_arg3 ;;
            esac
        elif [ "$ipo_argc" -eq 4 ] && [ "$ipo_arg3" = "--config" ]; then
            ipo_cfg_raw=$ipo_arg4
        else
            OWN_STATUS="Unknown"
            OWN_REASON="run.sh 参数数量或格式无法确认归属（argc=$ipo_argc）"
            return 0
        fi

        if [ -z "$ipo_cfg_raw" ]; then
            OWN_STATUS="Unknown"
            OWN_REASON="run.sh 配置路径为空"
            return 0
        fi
        ipo_cfg_resolved=$(resolve_path "$ipo_cfg_raw" "$ROOT_DIR") || {
            OWN_STATUS="Unknown"
            OWN_REASON="run.sh 配置路径无法规范化: $ipo_cfg_raw"
            return 0
        }
        if [ "$ipo_cfg_resolved" != "$RESOLVED_CONFIG" ]; then
            OWN_STATUS="Foreign"
            OWN_REASON="指向其他配置文件: $ipo_cfg_resolved"
            return 0
        fi
        OWN_STATUS="Owned"
        OWN_REASON=""
        return 0
    fi

    # Form 2: <ROOT_DIR>/wecom-agent-dock [run] -config <path>
    if [ "$ipo_arg1_base" = "wecom-agent-dock" ]; then
        case "$ipo_arg1" in
            /*) ipo_bin=$(resolve_path "$ipo_arg1" "/") || { OWN_STATUS="Unknown"; OWN_REASON="二进制路径无法规范化"; return 0; } ;;
            *)
                if [ -z "$ipo_norm_wd" ]; then
                    OWN_STATUS="Unknown"
                    OWN_REASON="相对二进制路径缺少 WorkingDirectory"
                    return 0
                fi
                ipo_bin=$(resolve_path "$ipo_arg1" "$ipo_norm_wd") || { OWN_STATUS="Unknown"; OWN_REASON="二进制路径无法规范化"; return 0; }
                ;;
        esac
        if [ "$ipo_bin" != "$EXPECTED_BIN" ]; then
            OWN_STATUS="Foreign"
            OWN_REASON="可执行文件指向其他目录: $ipo_bin"
            return 0
        fi
        case "$ipo_arg2" in
            check|stats|skills|init-config|setup|configure|bots|manage|projects|config|version|help|-v|--version|-h|-help|--help)
                OWN_STATUS="Foreign"
                OWN_REASON="非运行子命令: $ipo_arg2"
                return 0
                ;;
        esac
        ipo_cfg_raw=""
        if [ "$ipo_argc" -eq 4 ] && [ "$ipo_arg2" = "run" ] && { [ "$ipo_arg3" = "-config" ] || [ "$ipo_arg3" = "--config" ]; }; then
            ipo_cfg_raw=$ipo_arg4
        elif [ "$ipo_argc" -eq 3 ] && [ "$ipo_arg2" = "run" ]; then
            case "$ipo_arg3" in
                -config=*)  ipo_cfg_raw=${ipo_arg3#-config=} ;;
                --config=*) ipo_cfg_raw=${ipo_arg3#--config=} ;;
                *)          OWN_STATUS="Unknown"; OWN_REASON="wecom-agent-dock 参数无法确认归属"; return 0 ;;
            esac
        elif [ "$ipo_argc" -eq 3 ] && { [ "$ipo_arg2" = "-config" ] || [ "$ipo_arg2" = "--config" ]; }; then
            ipo_cfg_raw=$ipo_arg3
        elif [ "$ipo_argc" -eq 2 ]; then
            case "$ipo_arg2" in
                -config=*)  ipo_cfg_raw=${ipo_arg2#-config=} ;;
                --config=*) ipo_cfg_raw=${ipo_arg2#--config=} ;;
                *)          OWN_STATUS="Unknown"; OWN_REASON="未显式指定 -config，无法确认配置归属"; return 0 ;;
            esac
        else
            OWN_STATUS="Unknown"
            OWN_REASON="wecom-agent-dock 参数无法确认归属（argc=$ipo_argc）"
            return 0
        fi
        if [ -z "$ipo_cfg_raw" ]; then
            OWN_STATUS="Unknown"
            OWN_REASON="wecom-agent-dock -config 参数为空"
            return 0
        fi
        case "$ipo_cfg_raw" in
            /*) ipo_cfg_resolved=$(resolve_path "$ipo_cfg_raw" "/") || { OWN_STATUS="Unknown"; OWN_REASON="配置路径无法规范化"; return 0; } ;;
            *)
                if [ -z "$ipo_norm_wd" ]; then
                    OWN_STATUS="Unknown"
                    OWN_REASON="相对 -config 缺少 WorkingDirectory"
                    return 0
                fi
                ipo_cfg_resolved=$(resolve_path "$ipo_cfg_raw" "$ipo_norm_wd") || { OWN_STATUS="Unknown"; OWN_REASON="配置路径无法规范化"; return 0; }
                ;;
        esac
        if [ "$ipo_cfg_resolved" != "$RESOLVED_CONFIG" ]; then
            OWN_STATUS="Foreign"
            OWN_REASON="指向其他配置文件: $ipo_cfg_resolved"
            return 0
        fi
        OWN_STATUS="Owned"
        OWN_REASON=""
        return 0
    fi

    OWN_STATUS="Foreign"
    OWN_REASON="ProgramArguments 指向其他程序: $ipo_arg1"
    return 0
}

get_proc_cwd() {
    gpc_pid=$1
    if ! command -v lsof >/dev/null 2>&1; then
        return 1
    fi
    gpc_raw=$(lsof -a -p "$gpc_pid" -d cwd -Fn 2>/dev/null | awk '/^n/{sub(/^n/, ""); print; exit}')
    if [ -z "$gpc_raw" ]; then
        return 1
    fi
    resolve_path "$gpc_raw" "/"
}

# Verify ps -p "$pid" -o command= output belongs to $ROOT_DIR/wecom-agent-dock running $RESOLVED_CONFIG.
# Sets VERIFY_REASON on failure.
verify_process_cmd() {
    vpc_pid=$1
    vpc_cmd=$2
    VERIFY_REASON=""
    vpc_rest=""
    vpc_cwd=""

    if [ "$vpc_cmd" = "$EXPECTED_BIN" ]; then
        vpc_rest=""
    else
        case "$vpc_cmd" in
            "$EXPECTED_BIN "*)
                vpc_rest=${vpc_cmd#"$EXPECTED_BIN "}
                ;;
            "./wecom-agent-dock"|"./wecom-agent-dock "*)
                vpc_cwd=$(get_proc_cwd "$vpc_pid" || true)
                if [ -z "$vpc_cwd" ] || [ "$vpc_cwd" != "$ROOT_DIR" ]; then
                    VERIFY_REASON="相对可执行路径无法确认归属当前目录（cwd=${vpc_cwd:-未知}）"
                    return 1
                fi
                if [ "$vpc_cmd" = "./wecom-agent-dock" ]; then
                    vpc_rest=""
                else
                    vpc_rest=${vpc_cmd#"./wecom-agent-dock "}
                fi
                ;;
            *)
                VERIFY_REASON="进程可执行路径不是当前目录的 $EXPECTED_BIN"
                return 1
                ;;
        esac
    fi

    vpc_rest=$(trim_ws "$vpc_rest")

    # Reject non-run subcommands.
    case "${vpc_rest%% *}" in
        check|stats|skills|init-config|setup|configure|bots|manage|projects|config|version|help|-v|--version|-h|-help|--help)
            VERIFY_REASON="进程处于非运行子命令状态"
            return 1
            ;;
    esac
    case "$vpc_rest" in
        run)
            vpc_rest=""
            ;;
        run\ *)
            vpc_rest=${vpc_rest#run }
            vpc_rest=$(trim_ws "$vpc_rest")
            ;;
    esac

    if [ -z "$vpc_rest" ]; then
        if [ "$RESOLVED_CONFIG" != "$ROOT_DIR/config.yaml" ]; then
            VERIFY_REASON="进程未显式传入 -config，无法匹配目标配置 $RESOLVED_CONFIG"
            return 1
        fi
        if [ -z "$vpc_cwd" ]; then
            vpc_cwd=$(get_proc_cwd "$vpc_pid" || true)
        fi
        if [ -n "$vpc_cwd" ] && [ "$vpc_cwd" != "$ROOT_DIR" ]; then
            VERIFY_REASON="进程工作目录($vpc_cwd)与当前目录($ROOT_DIR)不一致"
            return 1
        fi
        return 0
    fi

    vpc_cfg_raw=""
    case "$vpc_rest" in
        -config\ *)   vpc_cfg_raw=${vpc_rest#-config } ;;
        --config\ *)  vpc_cfg_raw=${vpc_rest#--config } ;;
        -config=*)    vpc_cfg_raw=${vpc_rest#-config=} ;;
        --config=*)   vpc_cfg_raw=${vpc_rest#--config=} ;;
        *)
            VERIFY_REASON="进程包含无法确认的运行参数: $vpc_rest"
            return 1
            ;;
    esac
    vpc_cfg_raw=$(trim_ws "$vpc_cfg_raw")
    if [ -z "$vpc_cfg_raw" ]; then
        VERIFY_REASON="进程 -config 参数为空"
        return 1
    fi

    # Reject duplicate or extra flags appended after config path.
    case "$vpc_cfg_raw" in
        *" -config"*|*" --config"*|*" -h"*|*" --help"*)
            VERIFY_REASON="进程存在重复或额外参数，无法确认实际配置"
            return 1
            ;;
    esac

    if [ "$vpc_cfg_raw" = "$RESOLVED_CONFIG" ]; then
        return 0
    fi

    case "$vpc_cfg_raw" in
        /*)
            vpc_cfg_resolved=$(resolve_path "$vpc_cfg_raw" "/") || {
                VERIFY_REASON="无法规范化进程配置路径: $vpc_cfg_raw"
                return 1
            }
            ;;
        *)
            if [ -z "$vpc_cwd" ]; then
                vpc_cwd=$(get_proc_cwd "$vpc_pid" || true)
            fi
            vpc_base=${vpc_cwd:-$ROOT_DIR}
            vpc_cfg_resolved=$(resolve_path "$vpc_cfg_raw" "$vpc_base") || {
                VERIFY_REASON="无法规范化进程相对配置路径: $vpc_cfg_raw"
                return 1
            }
            ;;
    esac

    if [ "$vpc_cfg_resolved" != "$RESOLVED_CONFIG" ]; then
        VERIFY_REASON="进程配置路径($vpc_cfg_resolved)与目标配置($RESOLVED_CONFIG)不一致"
        return 1
    fi
    return 0
}

CONFIG_ARG=""
CONFIG_SET=0
LABEL="com.wecom-agent-dock.agent"
TIMEOUT=10
FORCE=0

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
            CONFIG_ARG=$2
            CONFIG_SET=1
            shift 2
            ;;
        --config=*)
            CONFIG_ARG=${1#--config=}
            if [ -z "$CONFIG_ARG" ]; then
                printf '%s\n' '错误：--config 参数值不能为空。' >&2
                usage
                exit 2
            fi
            CONFIG_SET=1
            shift
            ;;
        --label)
            if [ "$#" -lt 2 ] || [ -z "$2" ]; then
                printf '%s\n' '错误：--label 需要提供 LaunchAgent 标签。' >&2
                usage
                exit 2
            fi
            LABEL=$2
            shift 2
            ;;
        --label=*)
            LABEL=${1#--label=}
            if [ -z "$LABEL" ]; then
                printf '%s\n' '错误：--label 参数值不能为空。' >&2
                usage
                exit 2
            fi
            shift
            ;;
        --timeout)
            if [ "$#" -lt 2 ] || [ -z "$2" ]; then
                printf '%s\n' '错误：--timeout 需要提供正整数秒数。' >&2
                usage
                exit 2
            fi
            TIMEOUT=$2
            shift 2
            ;;
        --timeout=*)
            TIMEOUT=${1#--timeout=}
            shift
            ;;
        --force)
            FORCE=1
            shift
            ;;
        *)
            printf '错误：不支持的参数：%s\n' "$1" >&2
            usage
            exit 2
            ;;
    esac
done

if [ "$CONFIG_SET" -eq 0 ]; then
    CONFIG_ARG=${WECOM_AGENT_DOCK_CONFIG:-./config.yaml}
fi

if ! validate_label "$LABEL"; then
    printf '错误：--label 包含非法字符：%s\n' "$LABEL" >&2
    exit 2
fi

case "$TIMEOUT" in
    ''|*[!0-9]*|0)
        printf '错误：--timeout 必须为正整数秒数：%s\n' "$TIMEOUT" >&2
        exit 2
        ;;
esac

if [ -z "${HOME:-}" ]; then
    printf '%s\n' '错误：HOME 环境变量未设置，无法定位 LaunchAgents 与数据目录。' >&2
    exit 1
fi

RESOLVED_CONFIG=$(resolve_path "$CONFIG_ARG" "$ROOT_DIR") || {
    printf '错误：无法解析配置路径：%s\n' "$CONFIG_ARG" >&2
    exit 1
}

if [ ! -f "$RESOLVED_CONFIG" ]; then
    printf '错误：未找到配置文件 %s，无法安全定位运行实例。\n' "$RESOLVED_CONFIG" >&2
    exit 1
fi

RAW_DATA_DIR=$(parse_data_dir_raw "$RESOLVED_CONFIG") || {
    printf '错误：无法从配置文件 %s 解析有效的 data_dir（请显式配置顶层 data_dir 后重试）。\n' "$RESOLVED_CONFIG" >&2
    exit 1
}

DATA_DIR=$(resolve_path "$RAW_DATA_DIR" "$ROOT_DIR") || {
    printf '错误：无法规范化 data_dir 路径：%s\n' "$RAW_DATA_DIR" >&2
    exit 1
}

PLIST_PATH="$HOME/Library/LaunchAgents/${LABEL}.plist"
LAUNCHAGENT_STOPPED=0
UID_NUM=$(id -u)

# 1. Verify LaunchAgent plist ownership before calling launchctl bootout.
if [ -e "$PLIST_PATH" ] || [ -L "$PLIST_PATH" ]; then
    inspect_plist_ownership "$PLIST_PATH"
    case "$OWN_STATUS" in
        Owned)
            if command -v launchctl >/dev/null 2>&1 && launchctl print "gui/$UID_NUM/$LABEL" >/dev/null 2>&1; then
                printf '正在停止当前目录归属的 LaunchAgent：%s...\n' "$LABEL"
                if ! launchctl bootout "gui/$UID_NUM/$LABEL" 2>/dev/null; then
                    if launchctl print "gui/$UID_NUM/$LABEL" >/dev/null 2>&1; then
                        printf '错误：停止 LaunchAgent %s 失败（gui/%s/%s 仍在运行）。\n' "$LABEL" "$UID_NUM" "$LABEL" >&2
                        exit 5
                    fi
                fi
                LAUNCHAGENT_STOPPED=1
            fi
            ;;
        Foreign)
            printf '提示：LaunchAgent %s 不属于当前目录及目标配置（%s），已跳过。\n' "$LABEL" "$OWN_REASON"
            ;;
        *)
            printf '错误：LaunchAgent %s 无法确认归属或目标配置（%s），拒绝自动停止。\n' "$LABEL" "$OWN_REASON" >&2
            exit 2
            ;;
    esac
fi

# 2. Read PID from <data_dir>/wecom-agent-dock.lock and verify via ps -p "$pid" -o command=.
LOCK_FILE="$DATA_DIR/wecom-agent-dock.lock"
if [ ! -f "$LOCK_FILE" ]; then
    if [ "$LAUNCHAGENT_STOPPED" -eq 1 ]; then
        printf '已停止当前目录的 wecom-agent-dock 实例（LaunchAgent %s）。\n' "$LABEL"
    else
        printf '未发现当前目录对应的运行中 wecom-agent-dock 实例（锁文件不存在：%s）。\n' "$LOCK_FILE"
    fi
    exit 0
fi

RAW_PID=$(head -n 1 -- "$LOCK_FILE" 2>/dev/null || true)
PID=$(trim_ws "$RAW_PID")
case "$PID" in
    ''|*[!0-9]*|0)
        if [ "$LAUNCHAGENT_STOPPED" -eq 1 ]; then
            printf '已停止 LaunchAgent %s（锁文件 %s 不含有效 PID）。\n' "$LABEL" "$LOCK_FILE"
            exit 0
        fi
        printf '错误：锁文件 %s 中的 PID 无效，无法安全定位进程。\n' "$LOCK_FILE" >&2
        exit 2
        ;;
esac

PROC_CMD=$(ps -p "$PID" -o command= 2>/dev/null || true)
PROC_CMD=$(trim_ws "$PROC_CMD")
if [ -z "$PROC_CMD" ]; then
    if [ "$LAUNCHAGENT_STOPPED" -eq 1 ]; then
        printf '已停止当前目录的 wecom-agent-dock 实例（LaunchAgent %s，原 PID %s 已退出）。\n' "$LABEL" "$PID"
    else
        printf '未发现当前目录对应的运行中 wecom-agent-dock 实例（锁文件 PID %s 已退出，无需停止）。\n' "$PID"
    fi
    exit 0
fi

if ! verify_process_cmd "$PID" "$PROC_CMD"; then
    printf '错误：锁文件 PID %s 对应的进程不属于当前目录及目标配置（%s；实际命令：%s），拒绝发送终止信号。\n' "$PID" "$VERIFY_REASON" "$PROC_CMD" >&2
    exit 2
fi

# Re-verify immediately before signaling.
PRE_CMD=$(ps -p "$PID" -o command= 2>/dev/null || true)
PRE_CMD=$(trim_ws "$PRE_CMD")
if [ -z "$PRE_CMD" ] || ! verify_process_cmd "$PID" "$PRE_CMD"; then
    printf '目标进程 PID %s 在发送信号前已退出。\n' "$PID"
    exit 0
fi

printf '正在停止实例 PID %s（%s）...\n' "$PID" "$EXPECTED_BIN"
if ! kill -TERM "$PID" 2>/dev/null; then
    AFTER_KILL_CMD=$(ps -p "$PID" -o command= 2>/dev/null || true)
    AFTER_KILL_CMD=$(trim_ws "$AFTER_KILL_CMD")
    if [ -z "$AFTER_KILL_CMD" ]; then
        printf '已停止当前目录的 wecom-agent-dock 实例（PID %s）。\n' "$PID"
        exit 0
    fi
    printf '错误：向 PID %s 发送 SIGTERM 失败（可能权限不足）。\n' "$PID" >&2
    exit 5
fi

START_TS=$(date +%s)
DEADLINE=$((START_TS + TIMEOUT))
EXITED=0
while :; do
    CUR_CMD=$(ps -p "$PID" -o command= 2>/dev/null || true)
    CUR_CMD=$(trim_ws "$CUR_CMD")
    if [ -z "$CUR_CMD" ]; then
        EXITED=1
        break
    fi
    if ! verify_process_cmd "$PID" "$CUR_CMD"; then
        EXITED=1
        break
    fi
    NOW_TS=$(date +%s)
    if [ "$NOW_TS" -ge "$DEADLINE" ]; then
        break
    fi
    sleep 0.2 2>/dev/null || sleep 1
done

if [ "$EXITED" -eq 1 ]; then
    if [ "$LAUNCHAGENT_STOPPED" -eq 1 ]; then
        printf '已停止当前目录的 wecom-agent-dock 实例（LaunchAgent %s，PID %s）。\n' "$LABEL" "$PID"
    else
        printf '已停止当前目录的 wecom-agent-dock 实例（PID %s）。\n' "$PID"
    fi
    exit 0
fi

if [ "$FORCE" -eq 1 ]; then
    FORCE_CMD=$(ps -p "$PID" -o command= 2>/dev/null || true)
    FORCE_CMD=$(trim_ws "$FORCE_CMD")
    if [ -z "$FORCE_CMD" ] || ! verify_process_cmd "$PID" "$FORCE_CMD"; then
        printf '已停止当前目录的 wecom-agent-dock 实例（PID %s）。\n' "$PID"
        exit 0
    fi
    printf '等待优雅退出超时（%ss），正在强制终止已核验的 PID %s...\n' "$TIMEOUT" "$PID"
    if ! kill -KILL "$PID" 2>/dev/null; then
        printf '错误：向 PID %s 发送 SIGKILL 失败。\n' "$PID" >&2
        exit 5
    fi
    FORCE_DEADLINE=$(($(date +%s) + 3))
    while :; do
        CUR_CMD=$(ps -p "$PID" -o command= 2>/dev/null || true)
        CUR_CMD=$(trim_ws "$CUR_CMD")
        if [ -z "$CUR_CMD" ] || ! verify_process_cmd "$PID" "$CUR_CMD"; then
            printf '已强制停止当前目录的 wecom-agent-dock 实例（PID %s）。\n' "$PID"
            exit 0
        fi
        if [ "$(date +%s)" -ge "$FORCE_DEADLINE" ]; then
            break
        fi
        sleep 0.2 2>/dev/null || sleep 1
    done
fi

printf '错误：停止超时（已等待 %ss），目标进程 PID %s 仍在运行。可稍后重试、追加 --force，或确认后手动执行：kill -KILL %s\n' "$TIMEOUT" "$PID" "$PID" >&2
exit 3
