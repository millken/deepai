package chat

import "strings"

type slashCmd struct {
	Name string
	Desc string
}

var slashCommands = []slashCmd{
	{"help", "显示本帮助"},
	{"clear", "清空会话历史"},
	{"history", "显示对话历史"},
	{"sessions", "列出最近的会话"},
	{"new", "开始新会话"},
	{"fork", "分叉当前会话（新会话、同样的历史；锁丢失后可保住未保存的内容）"},
	{"title", "设置会话标题"},
	{"save", "保存会话元数据"},
	{"undo", "撤销上一回合"},
	{"compact", "立即压缩上下文（/compact [关注点说明]）"},
	{"learn", "把项目经验写入 .deepai/MEMORY.md（/learn [消息]）"},
	{"review", "对抗式审查最近的改动（/review [on|off|status]）"},
	{"plan", "进入计划模式（只读，先探索再写代码）"},
	{"grill-me", "反复追问直到对计划达成一致（/grill-me [主题或计划]）"},
	{"run", "退出计划模式（完整工具权限）"},
	{"model", "查看或切换模型与推理强度（/model [名称] [推理强度]，/model ? 打开选择器）"},
	{"effort", "查看或设置推理强度（/effort [low|medium|high|xhigh|max|disabled|default]）"},
	{"image", "附加图片：Ctrl+V、@路径 或 /image <路径>"},
	{"imagedetail", "设置视觉细节：/imagedetail [low|high]"},
	{"doctor", "检查环境：探测模型、技能与 MCP 服务器"},
	{"status", "显示已加载的工具/插件与工具调用统计"},
	{"workflow", "管理与运行多 Agent 工作流（/workflow [list|new|validate|run|clean]）"},
	{"exit", "退出 REPL"},
}

// matchSlashCommands returns the commands whose name starts with prefix, in
// declaration order. An empty prefix matches all.
func matchSlashCommands(prefix string) []slashCmd {
	prefix = strings.ToLower(prefix)
	var out []slashCmd
	for _, c := range slashCommands {
		if strings.HasPrefix(c.Name, prefix) {
			out = append(out, c)
		}
	}
	return out
}

func slashHelpText(custom []Command) string {
	lines := []string{"", "  命令："}
	for _, c := range slashCommands {
		lines = append(lines, "    /"+padRight(c.Name, 10)+c.Desc)
	}
	if len(custom) > 0 {
		lines = append(lines, "  自定义命令：")
		for _, c := range custom {
			lines = append(lines, "    /"+padRight(c.Name, 22)+c.Description)
		}
	}
	lines = append(lines, "")
	return strings.Join(lines, "\n")
}

func padRight(s string, n int) string {
	if len(s) >= n {
		return s + " "
	}
	return s + strings.Repeat(" ", n-len(s))
}
