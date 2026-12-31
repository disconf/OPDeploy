package template

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"opdeploy/internal/compiler"
	"opdeploy/internal/model"
)

// ParamField 自定义模板暴露给用户的可调参数
type ParamField struct {
	Key      string `json:"key"`
	Label    string `json:"label"`
	Default  string `json:"default"`
	Hint     string `json:"hint,omitempty"`
	Required bool   `json:"required,omitempty"`
}

// View 模板库接口视图（文件与参数、节点展开）
type View struct {
	model.Template
	Params []ParamField          `json:"params"`
	Nodes  []compiler.Node       `json:"nodes"`
	Files  map[string]string     `json:"files"`
}

var (
	reTplVar = regexp.MustCompile(`\{\{\s*tpl\.([a-zA-Z_][a-zA-Z0-9_]*)\s*\}\}`)
	reJinja  = regexp.MustCompile(`\{\{[^}]*\}\}|\$[A-Za-z_][A-Za-z0-9_]*`)
	reSecret = regexp.MustCompile(`(?i)(password\s*[:=]\s*["']?[^\s"'\n#]{6,}|passwd\s*[:=]\s*["']?[^\s"'\n#]{6,}|BEGIN (RSA |EC )?PRIVATE KEY|token\s*[:=]\s*["']?[A-Za-z0-9_-]{16,})`)
	reKey    = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
)

// HasSecret 检测明文凭据；先剔除 Jinja 表达式与 shell 变量引用，避免误判 lookup('env',...) 等安全写法。
func HasSecret(s string) bool {
	return reSecret.MatchString(reJinja.ReplaceAllString(s, ""))
}

// ValidatePatchFiles 校验局部补丁/编辑文件：禁止路径穿越、禁止写 inventory 与凭据文件、禁止明文口令。
func ValidatePatchFiles(files map[string]string) error {
	for name, content := range files {
		if name == "" || strings.Contains(name, "..") || strings.ContainsAny(name, "\r\n\\") || strings.HasPrefix(name, "/") {
			return fmt.Errorf("非法产物路径: %s", name)
		}
		if name == "inventory" || strings.HasPrefix(name, "host_vars/") || strings.HasPrefix(name, ".ssh") || strings.HasSuffix(name, ".key") {
			return fmt.Errorf("禁止在产物中定义 %s：inventory、host_vars 与私钥由平台安全注入", name)
		}
		if HasSecret(content) {
			return fmt.Errorf("产物 %s 含疑似明文口令/私钥/Token，须改用 Vault 引用或环境变量", name)
		}
	}
	return nil
}

// ValidateFiles 校验完整模板/产物文件集：除局部补丁规则外，必须包含 playbook.yml。
func ValidateFiles(files map[string]string) error {
	if len(files) == 0 {
		return errors.New("产物文件集合不能为空")
	}
	if _, ok := files["playbook.yml"]; !ok {
		return errors.New("产物必须包含 playbook.yml")
	}
	return ValidatePatchFiles(files)
}

// Render 将模板参数占位符 {{ tpl.<key> }} 渲染为实际值；未提供的参数使用模板默认值。
func Render(t model.Template, params map[string]string, nodes []compiler.Node) (map[string]string, error) {
	var fields []ParamField
	if t.ParamsJSON != "" {
		if err := json.Unmarshal([]byte(t.ParamsJSON), &fields); err != nil {
			return nil, fmt.Errorf("模板参数定义损坏: %w", err)
		}
	}
	var files map[string]string
	if t.FilesJSON != "" {
		if err := json.Unmarshal([]byte(t.FilesJSON), &files); err != nil {
			return nil, fmt.Errorf("模板文件集损坏: %w", err)
		}
	}
	if err := ValidateFiles(files); err != nil {
		return nil, err
	}
	values := map[string]string{}
	for _, f := range fields {
		if !reKey.MatchString(f.Key) {
			return nil, fmt.Errorf("非法参数键: %s", f.Key)
		}
		values[f.Key] = f.Default
	}
	for k, v := range params {
		if !reKey.MatchString(k) {
			return nil, fmt.Errorf("非法参数键: %s", k)
		}
		values[k] = v
	}
	for _, f := range fields {
		if f.Required && strings.TrimSpace(values[f.Key]) == "" {
			return nil, fmt.Errorf("参数 %s（%s）为必填项", f.Key, f.Label)
		}
	}
	out := map[string]string{}
	for name, content := range files {
		rendered := reTplVar.ReplaceAllStringFunc(content, func(m string) string {
			key := reTplVar.FindStringSubmatch(m)[1]
			return values[key]
		})
		out[name] = rendered
	}
	if err := ValidateFiles(out); err != nil {
		return nil, err
	}
	_ = nodes
	return out, nil
}

// ParseParams 解析模板参数定义
func ParseParams(raw string) ([]ParamField, error) {
	if strings.TrimSpace(raw) == "" {
		return []ParamField{}, nil
	}
	var out []ParamField
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ParseNodes 解析节点定义
func ParseNodes(raw string) ([]compiler.Node, error) {
	if strings.TrimSpace(raw) == "" {
		return []compiler.Node{}, nil
	}
	var out []compiler.Node
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ParseFiles 解析产物文件集
func ParseFiles(raw string) (map[string]string, error) {
	if strings.TrimSpace(raw) == "" {
		return map[string]string{}, nil
	}
	var out map[string]string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ToView 将模型转为前端视图（API Key 之类敏感字段不走这里）
func ToView(t model.Template) (View, error) {
	params, err := ParseParams(t.ParamsJSON)
	if err != nil {
		return View{}, err
	}
	nodes, err := ParseNodes(t.NodesJSON)
	if err != nil {
		return View{}, err
	}
	files, err := ParseFiles(t.FilesJSON)
	if err != nil {
		return View{}, err
	}
	return View{Template: t, Params: params, Nodes: nodes, Files: files}, nil
}
