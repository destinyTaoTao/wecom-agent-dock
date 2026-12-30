package main

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"gopkg.in/yaml.v3"
)

func botString(value string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value}
}

func botField(mapping *yaml.Node, key string) *yaml.Node {
	for i := 0; i < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			return mapping.Content[i+1]
		}
	}
	return nil
}

// Edit just the selected top-level list in its original, unexpanded form.
// Neither config.Parse nor config.Load can be used as a serialization source.
type botSection struct {
	doc, list  *yaml.Node
	start, end int
	eol        string
	indent     int
	dataRoot   string
}

func readBotSection(raw []byte, key string) (*botSection, error) {
	var doc yaml.Node
	if yaml.Unmarshal(raw, &doc) != nil || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode || doc.Content[0].Style != 0 {
		return nil, errEditYAML
	}
	s := &botSection{eol: "\n", indent: 2, start: len(raw), end: len(raw), dataRoot: "~/.wecom-agent-dock"}
	if data := botField(doc.Content[0], "data_dir"); data != nil && data.Value != "" {
		s.dataRoot = data.Value
	}
	if bytes.Contains(raw, []byte("\r\n")) {
		s.eol = "\r\n"
	}
	if bytes.ContainsAny(bytes.ReplaceAll(raw, []byte(s.eol), nil), "\r\n\u0085\u2028\u2029") {
		return nil, errEditYAML
	}
	fields := doc.Content[0].Content
	section := []byte(key + ": []")
	for i := 0; i < len(fields); i += 2 {
		if fields[i].ShortTag() == "!!merge" || fields[i].Column != 1 {
			return nil, errEditYAML
		}
		if fields[i].Value != key {
			continue
		}
		lines := bytes.SplitAfter(raw, []byte(s.eol))
		first, last := fields[i].Line-1, len(lines)
		if i+2 < len(fields) {
			last = fields[i+2].Line - 1
		}
		for last > first {
			line := bytes.TrimSpace(lines[last-1])
			if len(line) != 0 && line[0] != '#' {
				break
			}
			last--
		}
		s.start = 0
		for _, line := range lines[:first] {
			s.start += len(line)
		}
		if first == 0 && bytes.HasPrefix(raw, []byte("\ufeff")) {
			s.start += 3
		}
		for _, line := range lines[last:] {
			s.end -= len(line)
		}
		section = raw[s.start:s.end]
	}
	s.doc = &yaml.Node{}
	if yaml.Unmarshal(section, s.doc) != nil || len(s.doc.Content) != 1 || !plainBotYAML(s.doc) {
		return nil, errEditYAML
	}
	s.list = botField(s.doc.Content[0], key)
	if s.list == nil {
		return nil, errEditYAML
	}
	// An omitted admin list and a plain YAML null both mean no static
	// administrators. A scalar's column is not a list indentation level.
	if key == "admins" && s.list.Kind == yaml.ScalarNode && s.list.ShortTag() == "!!null" {
		// A block sequence cannot carry the scalar's end-of-line comment.
		field := s.doc.Content[0].Content[0]
		if field.LineComment == "" {
			field.LineComment, s.list.LineComment = s.list.LineComment, ""
		}
		s.list.Kind, s.list.Tag, s.list.Value, s.list.Column = yaml.SequenceNode, "!!seq", "", 0
	}
	if s.list.Kind != yaml.SequenceNode {
		return nil, errEditYAML
	}
	if s.list.Style == 0 && s.list.Column > 1 {
		s.indent = s.list.Column - 1
	}
	for _, n := range s.list.Content {
		if key == "bots" && n.Kind != yaml.MappingNode || key == "admins" && n.Kind != yaml.ScalarNode {
			return nil, errEditYAML
		}
	}
	return s, nil
}

func plainBotYAML(n *yaml.Node) bool {
	if n.Anchor != "" || n.Kind == yaml.AliasNode || n.ShortTag() == "!!merge" || n.Style&(yaml.TaggedStyle|yaml.LiteralStyle|yaml.FoldedStyle) != 0 {
		return false
	}
	for _, child := range n.Content {
		if !plainBotYAML(child) {
			return false
		}
	}
	return true
}

func (s *botSection) save(path string, before []byte) error {
	// An empty list is emitted inline as []. Its comment must follow the
	// brackets, otherwise the encoder puts [] after the key's comment.
	if len(s.list.Content) == 0 && s.list.LineComment == "" {
		field := s.doc.Content[0].Content[0]
		s.list.LineComment, field.LineComment = field.LineComment, ""
	}
	var part bytes.Buffer
	enc := yaml.NewEncoder(&part)
	enc.SetIndent(s.indent)
	if enc.Encode(s.doc) != nil || enc.Close() != nil {
		return errEditYAML
	}
	var data bytes.Buffer
	data.Write(before[:s.start])
	if s.start == len(before) && !bytes.HasSuffix(before, []byte(s.eol)) {
		data.WriteString(s.eol)
	}
	data.Write(bytes.ReplaceAll(part.Bytes(), []byte("\n"), []byte(s.eol)))
	data.Write(before[s.end:])
	return replaceConfigFile(path, before, data.Bytes())
}

func (w *setupWizard) addBot(path string, before []byte, cfg *config.Config, s *botSection) error {
	name, err := w.uniqueBotName(cfg, -1)
	if err != nil {
		return err
	}
	id, err := w.readCredential("Bot ID")
	if err != nil {
		return err
	}
	secret, err := w.readCredential("Bot Secret")
	if err != nil {
		return err
	}
	fmt.Fprintf(w.out, "将新增 %q，使用全局引擎 %s、%s 群模式和 %s 私聊策略。新机器人未设 allow_from，不继承其他机器人的名单。请先限制企微可见范围。\n", name, cfg.DefaultAgent, cfg.GroupMode, cfg.DMPolicy)
	if err := w.confirm(cfg, nil); err != nil {
		return err
	}
	// A private, uniquely created child directory gives the new file a safe
	// inherited ACL even on Windows with a manually configured data directory.
	base := filepath.Join(cfg.DataDir, "secrets")
	if !filepath.IsAbs(base) || strings.Contains(base, "${") || config.ExpandHome(string(config.ExpandEnvVars([]byte(s.dataRoot)))) != cfg.DataDir {
		return errors.New("新增机器人需要可用的绝对 data_dir 或 ~/ 路径。")
	}
	if info, err := os.Lstat(cfg.DataDir); err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("请先确认 data_dir 为本机已有的普通目录。")
	}
	if err := os.Mkdir(base, 0700); err != nil && !os.IsExist(err) {
		return errEditSave
	}
	if info, err := os.Lstat(base); err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errEditSave
	}
	dir, err := os.MkdirTemp(base, "bot-")
	if err != nil {
		return errEditSave
	}
	file := filepath.Join(dir, "credentials.yaml")
	if restrictSetupDir(dir) != nil || writeNewYAML(file, map[string]string{"bot_id": id, "bot_secret": secret}) != nil {
		_ = os.Remove(dir)
		return errEditSave
	}
	// Do not expand data_dir variables into the public configuration.
	reference := filepath.Join(s.dataRoot, "secrets", filepath.Base(dir), "credentials.yaml")
	s.list.Content = append(s.list.Content, &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Content: []*yaml.Node{
		botString("name"), botString(name), botString("credentials_file"), botString(reference),
	}})
	if err := s.save(path, before); err != nil {
		if os.Remove(file) != nil || os.Remove(dir) != nil {
			return errors.Join(err, errors.New("请核对 data_dir/secrets 中本次未启用的凭据。"))
		}
		return err
	}
	return nil
}

func credentialsPath(path, value string) string {
	file := config.ExpandHome(value)
	if !filepath.IsAbs(file) {
		file = filepath.Join(filepath.Dir(path), file)
	}
	return file
}

// Only recreate named YAML files next to the config or under this instance's
// secrets directory. A missing file must never turn into an arbitrary write.
func credentialRepairDir(path, file, data string) (os.FileInfo, error) {
	invalid := errors.New("请手工恢复凭据。仅可在配置同目录或 data_dir/secrets 下已有的本机普通目录中重建 YAML 文件。")
	ext := strings.ToLower(filepath.Ext(file))
	dir, err := filepath.Abs(filepath.Dir(file))
	if err != nil || (ext != ".yaml" && ext != ".yml") || !filepath.IsLocal(filepath.Base(file)) || strings.HasPrefix(dir, `\\`) {
		return nil, invalid
	}
	base, err := filepath.Abs(filepath.Dir(path))
	if err != nil {
		return nil, invalid
	}
	if dir != base {
		rel, err := filepath.Rel(filepath.Join(data, "secrets"), dir)
		if err != nil || !filepath.IsLocal(rel) || !filepath.IsAbs(data) {
			return nil, invalid
		}
		base = data
	}
	anchor, err := os.Lstat(base)
	if err != nil || !anchor.IsDir() || anchor.Mode()&os.ModeSymlink != 0 {
		return nil, invalid
	}
	var parent os.FileInfo
	for check := dir; ; check = filepath.Dir(check) {
		info, err := os.Lstat(check)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return nil, invalid
		}
		if parent == nil {
			parent = info
		}
		if os.SameFile(info, anchor) {
			return parent, nil
		}
		if check == filepath.Dir(check) {
			return nil, invalid
		}
	}
}

// Stage with private permissions before writing credentials. Link publishes
// the complete file without overwriting a file created during confirmation.
func repairCredential(path, file string, before, data []byte, parent os.FileInfo) error {
	dir, err := os.OpenRoot(filepath.Dir(file))
	if err != nil {
		return errEditChanged
	}
	defer dir.Close()
	if info, err := dir.Stat("."); err != nil || !os.SameFile(parent, info) {
		return errEditChanged
	}
	name := filepath.Base(file)
	guard, err := dir.OpenFile(name+".edit-lock", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return errEditChanged
	}
	defer dir.Remove(name + ".edit-lock")
	defer guard.Close()
	stage := ".dock-repair-" + rand.Text()
	if dir.Mkdir(stage, 0700) != nil {
		return errEditSave
	}
	defer dir.Remove(stage)
	if restrictSetupDir(filepath.Join(dir.Name(), stage)) != nil {
		return errEditSave
	}
	tmp := filepath.Join(stage, "credentials.yaml")
	out, err := dir.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return errEditSave
	}
	defer dir.Remove(tmp)
	_, writeErr := out.Write(data)
	if errors.Join(writeErr, out.Sync(), out.Close()) != nil {
		return errEditSave
	}
	created, err := dir.Lstat(tmp)
	if err != nil || !created.Mode().IsRegular() {
		return errEditSave
	}
	if raw, err := os.ReadFile(path); err != nil || !bytes.Equal(raw, before) {
		return errEditChanged
	}
	if err := dir.Link(tmp, name); err != nil {
		return errors.New("未能独占创建凭据文件。请核对原路径是否已恢复，以及文件系统是否支持硬链接。")
	}
	loaded, loadErr := config.Load(path)
	raw, readErr := os.ReadFile(path)
	info, err := os.Lstat(file)
	if err != nil || !os.SameFile(info, created) || info.Size() != int64(len(data)) {
		return errEditChanged
	}
	current, err := dir.ReadFile(name)
	if err != nil || !bytes.Equal(current, data) {
		return errEditChanged
	}
	if loadErr == nil && readErr == nil && bytes.Equal(raw, before) && loaded.ValidateForRun() == nil && groupDefaultsValid(loaded) {
		return nil
	}
	if dir.Remove(name) != nil {
		return errors.New("重建后的校验失败，文件可能已被修改，请手工核对独立凭据。")
	}
	return errors.New("重建后的配置未通过校验，已撤销本次创建。请核对 Bot ID 是否重复及其他配置。")
}

func (w *setupWizard) rotateBotCredentials(path string, before []byte, cfg *config.Config, index int) error {
	if strings.Contains(cfg.Bots[index].CredentialsFile, "${") || cfg.Bots[index].CredentialsFile == "" {
		return errors.New("请先核对 credentials_file 对应的路径变量。")
	}
	file := credentialsPath(path, cfg.Bots[index].CredentialsFile)
	invalid := errors.New("请核对该机器人的独立凭据文件和其他配置。未修改原文件。")
	info, err := os.Lstat(file)
	var repairDir os.FileInfo
	if errors.Is(err, os.ErrNotExist) {
		repairDir, err = credentialRepairDir(path, file, cfg.DataDir)
		if err != nil {
			return err
		}
	} else if err != nil || !info.Mode().IsRegular() || info.Size() > 65536 {
		return invalid
	}
	for i, bot := range cfg.Bots {
		if i == index || bot.CredentialsFile == "" {
			continue
		}
		other, err := os.Stat(credentialsPath(path, bot.CredentialsFile))
		if err != nil || info != nil && os.SameFile(info, other) {
			return errors.New("请核对各机器人是否使用独立且可读的凭据文件。")
		}
	}
	var old []byte
	if repairDir == nil {
		old, err = os.ReadFile(file)
		if err != nil {
			return invalid
		}
	} else {
		old = []byte("bot_id: ''\nbot_secret: ''\n")
	}
	var doc yaml.Node
	if yaml.Unmarshal(old, &doc) != nil || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode || !plainBotYAML(&doc) {
		return invalid
	}
	id, key := botField(doc.Content[0], "bot_id"), botField(doc.Content[0], "bot_secret")
	if id == nil || key == nil || id.Kind != yaml.ScalarNode || key.Kind != yaml.ScalarNode {
		return invalid
	}
	if cfg.Bots[index].WSURL != config.DefaultWSURL {
		fmt.Fprintln(w.out, "注意，该机器人使用自定义 ws_url。请先核对连接目标，重启时凭据会发往该地址。")
	}
	if repairDir != nil {
		fmt.Fprintf(w.out, "#%d 的独立凭据文件缺失。将按原 credentials_file 路径重建，不覆盖已有文件。请核对身份并重新填写两项。\n", index+1)
	} else {
		fmt.Fprintf(w.out, "将原地替换 #%d 的独立凭据，其他引用同一文件的实例也会受影响。请重新输入两项，保存前可取消。\n", index+1)
	}
	oldID := id.Value
	id.Value, err = w.readCredential("Bot ID")
	if err != nil {
		return err
	}
	key.Value, err = w.readCredential("Bot Secret")
	if err != nil {
		return err
	}
	id.Tag, key.Tag = "!!str", "!!str"
	data, err := yaml.Marshal(&doc)
	var pair map[string]string
	if err != nil || len(data) > 65536 || yaml.Unmarshal(data, &pair) != nil || len(pair) != 2 ||
		pair["bot_id"] != id.Value || pair["bot_secret"] != key.Value {
		return invalid
	}
	fmt.Fprintln(w.out, "只更新本机凭据，不修改企微后台，需重启生效。")
	prior := cfg
	if oldID != id.Value {
		fmt.Fprintf(w.out, "Bot ID 已变化或无法核对。新身份将沿用本实例的群数据、全局管理员、原 allow_from 准入设置、%s 群模式和 %s 私聊策略。跨组织请取消，改用独立实例和数据目录。\n", cfg.GroupMode, cfg.DMPolicy)
		prior = nil // Require the same explicit consent as adding a bot.
	}
	if err := w.confirm(cfg, prior); err != nil {
		return err
	}
	// Serialize with both configuration edits and credential rotations.
	guard, err := os.OpenFile(path+".edit-lock", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return errEditChanged
	}
	defer os.Remove(guard.Name())
	defer guard.Close()
	current, err := lockEditConfig(path)
	if err != nil {
		return errEditChanged
	}
	defer current.Close()
	if repairDir != nil {
		return repairCredential(path, file, before, data, repairDir)
	}
	return replaceCheckedFile(file, old, data, func(string) error {
		raw, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(before, raw) {
			return errEditChanged
		}
		loaded, err := config.Load(path)
		if err != nil || len(loaded.Bots) != len(cfg.Bots) || loaded.Bots[index].CredentialsFile != cfg.Bots[index].CredentialsFile {
			return invalid
		}
		loaded.Bots[index].BotID, loaded.Bots[index].BotSecret = id.Value, key.Value
		if loaded.ValidateForRun() != nil || !groupDefaultsValid(loaded) {
			return errors.New("新凭据未通过本机校验，请核对 Bot ID 是否重复及其他配置。")
		}
		return nil
	})
}
