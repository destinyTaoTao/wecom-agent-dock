package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"gopkg.in/yaml.v3"
)

var errEditYAML = errors.New("仅支持指定配置项和普通 YAML 键值，请核对格式或手动修改")
var errMixedLineEndings = errors.New("配置混用了不同换行符或包含特殊换行。请在编辑器中将整份文件的行尾统一为 LF 或 CRLF，保存后重试。未修改文件。")
var errEditChanged = errors.New("配置已变化、正被编辑或不是安全的普通文件，请重新读取后再试")
var errEditSave = errors.New("无法安全写入配置，请检查目录和文件权限")

// Use node locations in the original, unexpanded YAML. Never serialize a
// loaded Config: it contains credentials, resolved variables and defaults.
func editConfigYAML(before []byte, changes map[string]any) ([]byte, error) {
	// Re-resolve node positions after each edit. Two timeout edits may
	// create the same missing concurrency block or shift its first line.
	if len(changes) > 1 {
		keys := make([]string, 0, len(changes))
		for key := range changes {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			next, err := editConfigYAML(before, map[string]any{key: changes[key]})
			if err != nil {
				return nil, err
			}
			before = next
		}
		return before, nil
	}
	var doc yaml.Node
	if yaml.Unmarshal(before, &doc) != nil || len(doc.Content) != 1 {
		return nil, errEditYAML
	}
	raw, bom := strings.CutPrefix(string(before), "\ufeff")
	eol := "\n"
	if strings.Contains(raw, "\r\n") {
		eol = "\r\n"
	}
	if strings.ContainsAny(strings.ReplaceAll(raw, eol, ""), "\r\n\u0085\u2028\u2029") {
		return nil, errMixedLineEndings
	}
	lines := strings.Split(raw, eol)
	var addition string
	root := doc.Content[0]
	for key, change := range changes {
		if !slices.Contains(settingKeys, key) {
			return nil, errEditYAML
		}
		var value string
		switch key {
		case "sync.ttl_minutes", "concurrency.turn_timeout_seconds", "concurrency.queue_timeout_seconds":
			v, ok := change.(int)
			if !ok || v < 0 || (key != "sync.ttl_minutes" && (v == 0 || int64(v) > config.MaxTimeoutSec)) {
				return nil, errEditYAML
			}
			value = strconv.Itoa(v)
		case "agents.claude.use_model_settings":
			v, ok := change.(bool)
			if !ok {
				return nil, errEditYAML
			}
			value = strconv.FormatBool(v)
		default:
			v, ok := change.(string)
			if !ok || strings.ContainsAny(v, "\r\n\x00") || (key != "project_root" && !strings.Contains(key, ".") && strings.TrimSpace(v) == "") {
				return nil, errEditYAML
			}
			value = strconv.Quote(v)
		}
		parent := root
		parts := strings.Split(key, ".")
		for pos, part := range parts {
			if parent.Kind != yaml.MappingNode || parent.Style != 0 || parent.Anchor != "" || len(parent.Content) == 0 {
				return nil, errEditYAML
			}
			var k, v *yaml.Node
			for i := 0; i < len(parent.Content); i += 2 {
				name := parent.Content[i]
				if name.ShortTag() == "!!merge" {
					return nil, errEditYAML
				}
				if name.Value == part {
					k, v = name, parent.Content[i+1]
				}
			}
			if k == nil {
				indent := strings.Repeat(" ", parent.Content[0].Column-1)
				var add strings.Builder
				for _, field := range parts[pos : len(parts)-1] {
					add.WriteString(indent + field + ":" + eol)
					indent += "  "
				}
				add.WriteString(indent + parts[len(parts)-1] + ": " + value + eol)
				if parent == root && !strings.Contains(raw, "\n...") {
					addition = add.String()
				} else {
					i := parent.Content[0].Line - 1
					lines[i] = add.String() + lines[i]
				}
				break
			}
			if pos < len(parts)-1 {
				parent = v
				continue
			}
			if v.Kind != yaml.ScalarNode || v.Anchor != "" || v.Line != k.Line || v.Line > len(lines) || v.Style&(yaml.LiteralStyle|yaml.FoldedStyle|yaml.TaggedStyle) != 0 {
				return nil, errEditYAML
			}
			line := lines[v.Line-1]
			start := v.Column - 1
			if start < 0 || start > len([]rune(line)) {
				return nil, errEditYAML
			}
			prefix := string([]rune(line)[:start])
			end := len(line)
			if v.LineComment != "" {
				end = strings.LastIndex(line, v.LineComment)
			} else if k.LineComment != "" {
				end = strings.LastIndex(line, k.LineComment)
			}
			if end < len(prefix) || !strings.HasSuffix(strings.TrimSpace(prefix), ":") {
				return nil, errEditYAML
			}
			suffix := line[len(strings.TrimRight(line[:end], " \t")):]
			if strings.HasSuffix(prefix, ":") {
				prefix += " "
			}
			lines[v.Line-1] = prefix + value + suffix
		}
	}
	raw = strings.Join(lines, eol)
	if addition != "" {
		if !strings.HasSuffix(raw, eol) {
			raw += eol
		}
		raw += addition
	}
	if bom {
		raw = "\ufeff" + raw
	}
	return []byte(raw), nil
}

func editConfigFile(path string, before []byte, changes map[string]any) error {
	data, err := editConfigYAML(before, changes)
	if err != nil {
		return err
	}
	return replaceConfigFile(path, before, data)
}

func replaceConfigFile(path string, before, data []byte) error {
	return replaceCheckedFile(path, before, data, func(name string) error {
		loaded, err := config.Load(name)
		invalid := errors.New("新配置未通过校验，请检查配置项、凭据引用和引擎兼容性")
		if err != nil || loaded.ValidateForRun() != nil {
			return invalid
		}
		eng := agent.NewEngine(loaded.Agents, agent.PoolOptions{})
		defer eng.Close()
		if eng.ValidateGroupDefaults(loaded) != nil {
			return invalid
		}
		return nil
	})
}

func editLockError(path string, err error) error {
	if errors.Is(err, os.ErrExist) {
		return fmt.Errorf("%w。发现同目录锁文件 %s.edit-lock，请先确认没有其他编辑进程，再清理残留锁", errEditChanged, filepath.Base(path))
	}
	return errEditChanged
}

// Keep the writer lock through replacement even on Windows, where the old
// file has to be closed before the rename. Never reclaim another writer's lock.
func acquireEditLock(path string) (func(), error) {
	guard, err := os.OpenFile(path+".edit-lock", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, editLockError(path, err)
	}
	return func() {
		guard.Close()
		os.Remove(guard.Name())
	}, nil
}

func replaceCheckedFile(path string, before, data []byte, validate func(string) error) error {
	original, err := os.Lstat(path)
	if err != nil || !original.Mode().IsRegular() || original.Mode().Perm()&0200 == 0 {
		return errEditChanged
	}
	unlock, err := acquireEditLock(path)
	if err != nil {
		return err
	}
	defer unlock()
	current, err := lockEditConfig(path)
	if err != nil {
		return errEditChanged
	}
	defer current.Close()
	unchanged := func() bool {
		live, err := os.Lstat(path)
		if err != nil || !os.SameFile(original, live) {
			return false
		}
		info, err := current.Stat()
		if err != nil || !os.SameFile(info, live) {
			return false
		}
		data, err := io.ReadAll(io.NewSectionReader(current, 0, int64(len(before))+1))
		return err == nil && bytes.Equal(data, before)
	}
	if !unchanged() {
		return errEditChanged
	}
	temp, err := os.CreateTemp(filepath.Dir(path), ".dock-config-*.tmp")
	if err != nil {
		return errEditSave
	}
	name := temp.Name()
	defer os.Remove(name)
	defer temp.Close()
	if protectEditConfig(current, temp) != nil {
		return errEditSave
	}
	if _, err = temp.Write(data); err != nil || temp.Sync() != nil || temp.Close() != nil {
		return errEditSave
	}
	if err := validate(name); err != nil {
		return err
	}
	candidate, err := os.ReadFile(name)
	if err != nil || !bytes.Equal(candidate, data) || !unchanged() {
		return errEditChanged
	}
	if current.Close() != nil || os.Rename(name, path) != nil {
		return errEditSave
	}
	return nil
}
