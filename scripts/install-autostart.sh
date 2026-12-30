#!/bin/sh
set -eu

usage() {
    printf '%s\n' 'usage: sh scripts/install-autostart.sh [--config <path>] [--label <launchd-label>] [--start-now] [--uninstall]' >&2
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

validate_label() {
    VL_IN=$1 awk 'BEGIN {
        s = ENVIRON["VL_IN"]
        if (s == "" || index(s, "..") > 0) exit 1
        if (s !~ /^[A-Za-z0-9][A-Za-z0-9._-]*$/) exit 1
        exit 0
    }'
}

xml_escape() {
    XML_IN=$1 awk 'BEGIN {
        s = ENVIRON["XML_IN"]
        gsub(/&/, "\\&amp;", s)
        gsub(/</, "\\&lt;", s)
        gsub(/>/, "\\&gt;", s)
        gsub(/"/, "\\&quot;", s)
        gsub(/\047/, "\\&apos;", s)
        printf "%s", s
        exit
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

# Parse optional top-level data_dir from YAML config for launchd log placement.
# Returns 0 with resolved value on stdout, 2 when data_dir key is omitted,
# or 1 when present but invalid/duplicate/unresolved.
parse_data_dir_optional() {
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
                exit 1
            }
            sub(/^data_dir[ \t]*:/, "", line)
            val = parse_yaml_scalar(line)
            if (val == "") {
                bad = 1
                exit 1
            }
            if (index(val, "${") > 0) {
                val = expand_env(val)
                if (val == "") {
                    bad = 1
                    exit 1
                }
            }
            result = val
        }
    }
    END {
        if (bad) exit 1
        if (found == 0) exit 2
        if (result == "") exit 1
        printf "%s\n", result
    }' "$1"
}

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

# Build deduplicated PATH combining current shell PATH with standard macOS CLI directories.
# Never captures any other environment variable or secret.
build_safe_path() {
    BP_CUR=${PATH:-} BP_HOME=$HOME awk 'BEGIN {
        raw = ENVIRON["BP_CUR"] ":/opt/homebrew/bin:/opt/homebrew/sbin:/usr/local/bin:/usr/local/sbin:" ENVIRON["BP_HOME"] "/.local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
        n = split(raw, parts, ":")
        out = ""
        for (i = 1; i <= n; i++) {
            p = parts[i]
            if (p == "" || p == ".") continue
            if (index(p, "\n") > 0 || index(p, "\r") > 0) continue
            if (!(p in seen)) {
                seen[p] = 1
                out = (out == "" ? p : out ":" p)
            }
        }
        printf "%s", out
        exit
    }'
}

CONFIG_ARG=""
CONFIG_SET=0
LABEL="com.wecom-agent-dock.agent"
START_NOW=0
UNINSTALL=0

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
        --start-now)
            START_NOW=1
            shift
            ;;
        --uninstall)
            UNINSTALL=1
            shift
            ;;
        *)
            printf '错误：不支持的参数：%s\n' "$1" >&2
            usage
            exit 2
            ;;
    esac
done

if [ "$START_NOW" -eq 1 ] && [ "$UNINSTALL" -eq 1 ]; then
    printf '%s\n' '错误：--start-now 与 --uninstall 不能同时使用。' >&2
    usage
    exit 2
fi

if [ "$CONFIG_SET" -eq 0 ]; then
    CONFIG_ARG=${WECOM_AGENT_DOCK_CONFIG:-./config.yaml}
fi

if ! validate_label "$LABEL"; then
    printf '错误：--label 包含非法字符：%s\n' "$LABEL" >&2
    exit 2
fi

if [ -z "${HOME:-}" ]; then
    printf '%s\n' '错误：HOME 环境变量未设置，无法定位 ~/Library/LaunchAgents。' >&2
    exit 1
fi

if has_ctrl_chars "$ROOT_DIR" || has_ctrl_chars "$HOME"; then
    printf '%s\n' '错误：目录路径包含非法控制字符，拒绝生成 LaunchAgent 配置。' >&2
    exit 1
fi

RESOLVED_CONFIG=$(resolve_path "$CONFIG_ARG" "$ROOT_DIR") || {
    printf '错误：无法解析配置路径：%s\n' "$CONFIG_ARG" >&2
    exit 1
}

AGENTS_DIR="$HOME/Library/LaunchAgents"
PLIST_PATH="$AGENTS_DIR/${LABEL}.plist"
UID_NUM=$(id -u)

if [ "$UNINSTALL" -eq 1 ]; then
    if [ ! -e "$PLIST_PATH" ] && [ ! -L "$PLIST_PATH" ]; then
        printf '未找到 LaunchAgent 自启配置：%s\n' "$PLIST_PATH"
        exit 0
    fi
    inspect_plist_ownership "$PLIST_PATH"
    if [ "$OWN_STATUS" != "Owned" ]; then
        printf '错误：拒绝卸载 LaunchAgent %s：已有配置不属于当前目录及目标配置或无法确认归属（原因：%s；当前目录：%s；目标配置：%s）。请在原目录并使用对应配置执行卸载。\n' \
            "$LABEL" "$OWN_REASON" "$ROOT_DIR" "$RESOLVED_CONFIG" >&2
        exit 1
    fi
    if command -v launchctl >/dev/null 2>&1 && launchctl print "gui/$UID_NUM/$LABEL" >/dev/null 2>&1; then
        if ! launchctl bootout "gui/$UID_NUM/$LABEL" 2>/dev/null; then
            if launchctl print "gui/$UID_NUM/$LABEL" >/dev/null 2>&1; then
                printf '错误：卸载前停止 LaunchAgent %s 失败。\n' "$LABEL" >&2
                exit 1
            fi
        fi
    fi
    rm -f -- "$PLIST_PATH"
    printf '已卸载 LaunchAgent 登录自启配置：%s（归属目录：%s，配置：%s）\n' "$LABEL" "$ROOT_DIR" "$RESOLVED_CONFIG"
    exit 0
fi

if [ ! -f "$RESOLVED_CONFIG" ]; then
    printf '错误：未找到配置文件 %s，请先完成配置。\n' "$RESOLVED_CONFIG" >&2
    exit 1
fi

set +e
RAW_DATA_DIR=$(parse_data_dir_optional "$RESOLVED_CONFIG")
DATA_DIR_RC=$?
set -e
if [ "$DATA_DIR_RC" -eq 2 ]; then
    RAW_DATA_DIR="~/.wecom-agent-dock"
elif [ "$DATA_DIR_RC" -ne 0 ]; then
    printf '错误：配置文件 %s 中的 data_dir 格式无效或环境变量未设置。\n' "$RESOLVED_CONFIG" >&2
    exit 1
fi

DATA_DIR=$(resolve_path "$RAW_DATA_DIR" "$ROOT_DIR") || {
    printf '错误：无法规范化 data_dir 路径：%s\n' "$RAW_DATA_DIR" >&2
    exit 1
}

if [ -e "$PLIST_PATH" ] || [ -L "$PLIST_PATH" ]; then
    inspect_plist_ownership "$PLIST_PATH"
    if [ "$OWN_STATUS" != "Owned" ]; then
        printf '错误：拒绝覆盖 LaunchAgent %s：已存在不属于当前目录及目标配置或无法确认归属的同名配置（原因：%s；当前目录：%s；目标配置：%s）。如需多实例请通过 --label 指定独立标签，或先在原目录执行卸载。\n' \
            "$LABEL" "$OWN_REASON" "$ROOT_DIR" "$RESOLVED_CONFIG" >&2
        exit 1
    fi
fi

SAFE_PATH=$(build_safe_path)
if [ -z "$SAFE_PATH" ]; then
    printf '%s\n' '错误：无法构建有效的 LaunchAgent PATH 环境变量。' >&2
    exit 1
fi

STDOUT_LOG="$DATA_DIR/launchd.stdout.log"
STDERR_LOG="$DATA_DIR/launchd.stderr.log"

ESC_LABEL=$(xml_escape "$LABEL")
ESC_RUN_SCRIPT=$(xml_escape "$EXPECTED_RUN_SCRIPT")
ESC_CONFIG=$(xml_escape "$RESOLVED_CONFIG")
ESC_ROOT_DIR=$(xml_escape "$ROOT_DIR")
ESC_PATH=$(xml_escape "$SAFE_PATH")
ESC_STDOUT_LOG=$(xml_escape "$STDOUT_LOG")
ESC_STDERR_LOG=$(xml_escape "$STDERR_LOG")

mkdir -p -- "$AGENTS_DIR" "$DATA_DIR"

TMP_PLIST="$AGENTS_DIR/.${LABEL}.plist.tmp.$$"
trap 'rm -f -- "$TMP_PLIST"' EXIT HUP INT TERM

cat > "$TMP_PLIST" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key>
    <string>${ESC_LABEL}</string>
    <key>ProgramArguments</key>
    <array>
        <string>/bin/sh</string>
        <string>${ESC_RUN_SCRIPT}</string>
        <string>--config</string>
        <string>${ESC_CONFIG}</string>
    </array>
    <key>WorkingDirectory</key>
    <string>${ESC_ROOT_DIR}</string>
    <key>LimitLoadToSessionType</key>
    <string>Aqua</string>
    <key>RunAtLoad</key>
    <true/>
    <key>KeepAlive</key>
    <dict>
        <key>SuccessfulExit</key>
        <false/>
    </dict>
    <key>ThrottleInterval</key>
    <integer>10</integer>
    <key>EnvironmentVariables</key>
    <dict>
        <key>PATH</key>
        <string>${ESC_PATH}</string>
    </dict>
    <key>StandardOutPath</key>
    <string>${ESC_STDOUT_LOG}</string>
    <key>StandardErrorPath</key>
    <string>${ESC_STDERR_LOG}</string>
</dict>
</plist>
EOF

chmod 644 "$TMP_PLIST"
if command -v plutil >/dev/null 2>&1; then
    if ! plutil -lint "$TMP_PLIST" >/dev/null 2>&1; then
        printf '错误：生成的 plist 未通过 plutil -lint 校验：%s\n' "$TMP_PLIST" >&2
        exit 1
    fi
fi

mv -f -- "$TMP_PLIST" "$PLIST_PATH"
trap - EXIT HUP INT TERM

printf '已写入 macOS LaunchAgent 登录自启配置：%s\n' "$PLIST_PATH"
printf '  Label: %s\n' "$LABEL"
printf '  工作目录: %s\n' "$ROOT_DIR"
printf '  配置文件: %s\n' "$RESOLVED_CONFIG"
printf '  会话类型: Aqua（支持图形会话与 osascript 扫码授权弹窗）\n'
printf '  启动日志: %s\n' "$STDOUT_LOG"

if [ "$START_NOW" -eq 1 ]; then
    if ! command -v launchctl >/dev/null 2>&1; then
        printf '%s\n' '错误：未找到 launchctl 命令，无法立即加载 LaunchAgent。' >&2
        exit 1
    fi
    if launchctl print "gui/$UID_NUM/$LABEL" >/dev/null 2>&1; then
        launchctl bootout "gui/$UID_NUM/$LABEL" >/dev/null 2>&1 || true
    fi
    launchctl enable "gui/$UID_NUM/$LABEL" >/dev/null 2>&1 || true
    launchctl bootstrap "gui/$UID_NUM" "$PLIST_PATH"
    printf '已加载并启动 LaunchAgent：gui/%s/%s\n' "$UID_NUM" "$LABEL"
else
    printf '立即启动：sh scripts/install-autostart.sh --label "%s" --config "%s" --start-now\n' "$LABEL" "$RESOLVED_CONFIG"
fi

printf '查看状态：launchctl print gui/%s/%s\n' "$UID_NUM" "$LABEL"
printf '停止实例：sh scripts/stop.sh --label "%s" --config "%s"\n' "$LABEL" "$RESOLVED_CONFIG"
printf '卸载自启：sh scripts/install-autostart.sh --label "%s" --config "%s" --uninstall\n' "$LABEL" "$RESOLVED_CONFIG"
