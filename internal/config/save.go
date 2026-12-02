package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strings"

	"gopkg.in/yaml.v3"

	"feishu-alert-bot/internal/model"
)

// SaveChatConfig 在确认当前配置文件具备写权限的前提下，将当前会话（群或单聊）的配置信息
// 原地更新/写入配置文件的 groups 节点下（使用 yaml.Node AST 保留原文件注释与其他段落，不泄露环境变量密钥）。
// suggestedName 可传入从飞书获取的群名称或用户昵称；当 forceName 为 true 时强制覆写已有配置的 name。
func (c *Config) SaveChatConfig(chatID, chatType, suggestedName string, forceName bool) (string, model.GroupContext, error) {
	chatID = strings.TrimSpace(chatID)
	if chatID == "" {
		return "", model.GroupContext{}, errors.New("当前会话 chat_id 为空，无法保存")
	}
	suggestedName = strings.TrimSpace(suggestedName)

	c.mu.Lock()
	defer c.mu.Unlock()

	path := strings.TrimSpace(c.configPath)
	if path == "" {
		return "", model.GroupContext{}, errors.New("当前服务未通过配置文件启动（仅使用环境变量），无法写入 config.yaml")
	}

	info, err := os.Stat(path)
	if err != nil {
		return path, model.GroupContext{}, fmt.Errorf("无法访问配置文件 %q: %w", path, err)
	}
	if info.IsDir() {
		return path, model.GroupContext{}, fmt.Errorf("配置路径 %q 是目录而非文件", path)
	}

	// 通过真实打开写句柄检测写权限（准确兼容 Windows ACL 与 Linux/Docker :ro 只读挂载）
	probe, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return path, model.GroupContext{}, fmt.Errorf("当前配置文件无写权限，未修改磁盘文件: %w", err)
	}
	_ = probe.Close()

	// 计算当前会话需要持久化的目标 GroupConfig 与运行时 GroupContext
	targetGroupCfg, targetCtx := c.buildPersistGroupLocked(chatID, chatType, suggestedName, forceName)

	raw, err := os.ReadFile(path)
	if err != nil {
		return path, targetCtx, fmt.Errorf("读取配置文件失败: %w", err)
	}

	updated, err := upsertGroupInYAML(raw, chatID, targetGroupCfg)
	if err != nil {
		return path, targetCtx, fmt.Errorf("更新 YAML 配置结构失败: %w", err)
	}

	// 直接覆盖写入（兼容 Docker 单文件 bind-mount 场景，避免 rename 触发 EBUSY）
	if err := os.WriteFile(path, updated, info.Mode().Perm()); err != nil {
		return path, targetCtx, fmt.Errorf("写入配置文件失败: %w", err)
	}

	// 落盘成功后同步更新内存配置，使该会话立即处于已配置状态
	if c.Groups == nil {
		c.Groups = make(map[string]GroupConfig)
	}
	c.Groups[chatID] = targetGroupCfg
	delete(c.groupOverrides, chatID)
	targetCtx.Configured = true

	return path, targetCtx, nil
}

func (c *Config) buildPersistGroupLocked(chatID, chatType, suggestedName string, forceName bool) (GroupConfig, model.GroupContext) {
	overrides := c.groupOverrides[chatID]

	var merged GroupConfig
	_, exists := c.Groups[chatID]
	if exists {
		merged = c.Groups[chatID]
	} else {
		merged = GroupConfig{
			Environment: c.DefaultGroup.Environment,
			Service:     c.DefaultGroup.Service,
			GitBranch:   c.Git.DefaultBranch,
			TriggerMode: c.DefaultGroup.TriggerMode,
		}
	}

	// 将运行时通过 /set 修改的全部字段合并进待持久化的 GroupConfig
	_, nameExplicitlySet := overrides["name"]
	if v, ok := overrides["name"]; ok {
		merged.Name = v
	}
	if v, ok := overrides["environment"]; ok {
		merged.Environment = v
	}
	if v, ok := overrides["service"]; ok {
		merged.Service = v
	}
	if v, ok := overrides["git_repo_url"]; ok {
		merged.GitRepoURL = v
	}
	if v, ok := overrides["git_local_path"]; ok {
		merged.GitLocalPath = v
	}
	if v, ok := overrides["git_branch"]; ok {
		merged.GitBranch = v
	}
	if v, ok := overrides["trigger_mode"]; ok {
		merged.TriggerMode = v
	}
	if v, ok := overrides["extra_prompt"]; ok {
		merged.ExtraPrompt = v
	}

	if strings.TrimSpace(merged.GitBranch) == "" {
		merged.GitBranch = c.Git.DefaultBranch
	}

	// 处理名称：显式 /save 自定义名优先；否则对新会话或占位名自动采用飞书群名/用户昵称
	curName := strings.TrimSpace(merged.Name)
	isPlaceholderName := curName == "" || curName == chatID || curName == "私聊会话" || curName == "默认告警群" || curName == strings.TrimSpace(c.DefaultGroup.Name)
	if forceName && suggestedName != "" {
		merged.Name = suggestedName
	} else if !nameExplicitlySet && suggestedName != "" && (!exists || isPlaceholderName) {
		merged.Name = suggestedName
	} else if strings.TrimSpace(merged.Name) == "" {
		if chatType == "p2p" {
			merged.Name = "私聊会话"
		} else {
			merged.Name = firstNonEmpty(c.DefaultGroup.Name, chatID)
		}
	}

	ctx := model.GroupContext{
		ChatID:       chatID,
		Name:         merged.Name,
		Environment:  firstNonEmpty(merged.Environment, c.DefaultGroup.Environment),
		Service:      firstNonEmpty(merged.Service, c.DefaultGroup.Service),
		GitRepoURL:   firstNonEmpty(merged.GitRepoURL, c.Git.DefaultRepoURL),
		GitLocalPath: firstNonEmpty(merged.GitLocalPath, c.Git.DefaultLocalPath),
		GitBranch:    merged.GitBranch,
		TriggerMode:  firstNonEmpty(merged.TriggerMode, c.DefaultGroup.TriggerMode),
		ExtraPrompt:  joinPrompts(c.DefaultGroup.ExtraPrompt, merged.ExtraPrompt),
		Configured:   true,
	}
	if merged.GitRepoURL != "" && merged.GitLocalPath == "" {
		ctx.GitLocalPath = ""
	}
	if merged.GitLocalPath != "" && merged.GitRepoURL == "" {
		ctx.GitRepoURL = ""
	}
	return merged, ctx
}

// upsertGroupInYAML 使用 yaml.v3 Node AST 原地更新或插入 groups.<chatID>，保留原文件其余字段与注释。
func upsertGroupInYAML(raw []byte, chatID string, grp GroupConfig) ([]byte, error) {
	var doc yaml.Node
	if len(bytes.TrimSpace(raw)) == 0 {
		doc = yaml.Node{
			Kind: yaml.DocumentNode,
			Content: []*yaml.Node{
				{Kind: yaml.MappingNode, Tag: "!!map"},
			},
		}
	} else {
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			return nil, err
		}
	}

	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		doc = yaml.Node{
			Kind: yaml.DocumentNode,
			Content: []*yaml.Node{
				{Kind: yaml.MappingNode, Tag: "!!map"},
			},
		}
	}

	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return nil, errors.New("YAML 根节点必须是映射对象")
	}

	groupsNode := ensureMappingKey(root, "groups", 0)
	chatNode := ensureMappingKey(groupsNode, chatID, yaml.DoubleQuotedStyle)

	syncScalarField(chatNode, "name", grp.Name)
	syncScalarField(chatNode, "environment", grp.Environment)
	syncScalarField(chatNode, "service", grp.Service)
	syncScalarField(chatNode, "git_repo_url", grp.GitRepoURL)
	syncScalarField(chatNode, "git_local_path", grp.GitLocalPath)
	syncScalarField(chatNode, "git_branch", grp.GitBranch)
	syncScalarField(chatNode, "trigger_mode", grp.TriggerMode)
	syncScalarField(chatNode, "extra_prompt", grp.ExtraPrompt)

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		_ = enc.Close()
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func ensureMappingKey(parent *yaml.Node, key string, keyStyle yaml.Style) *yaml.Node {
	for i := 0; i+1 < len(parent.Content); i += 2 {
		if parent.Content[i].Value == key {
			val := parent.Content[i+1]
			if val.Kind != yaml.MappingNode {
				val = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
				parent.Content[i+1] = val
			}
			// 展开行内风格 {} 为标准块级映射，便于阅读
			val.Style = 0
			return val
		}
	}

	kNode := &yaml.Node{
		Kind:  yaml.ScalarNode,
		Tag:   "!!str",
		Value: key,
		Style: keyStyle,
	}
	vNode := &yaml.Node{
		Kind: yaml.MappingNode,
		Tag:  "!!map",
	}
	parent.Content = append(parent.Content, kNode, vNode)
	return vNode
}

func syncScalarField(mapping *yaml.Node, key, value string) {
	if value == "" {
		deleteMappingKey(mapping, key)
		return
	}
	setScalarField(mapping, key, value)
}

func deleteMappingKey(mapping *yaml.Node, key string) {
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			mapping.Content = append(mapping.Content[:i], mapping.Content[i+2:]...)
			return
		}
	}
}

func setScalarField(mapping *yaml.Node, key, value string) {
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			val := mapping.Content[i+1]
			val.Kind = yaml.ScalarNode
			val.Tag = "!!str"
			val.Value = value
			return
		}
	}
	mapping.Content = append(mapping.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value, Style: yaml.DoubleQuotedStyle},
	)
}
