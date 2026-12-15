package feishu

import (
	"encoding/json"
	"fmt"
	"maps"
	"strings"

	"fuga/internal/serve/mobile"
)

const maxFeishuCardBytes = 28 << 10

// RenderCardV2 converts a channel-agnostic mobile.CardDoc into a Feishu Card JSON 2.0 object.
func RenderCardV2(doc mobile.CardDoc) map[string]any {
	header := map[string]any{
		"template": feishuHeaderTemplate(doc.Tone),
		"title":    plainText(doc.Title),
	}
	if strings.TrimSpace(doc.Subtitle) != "" {
		header["subtitle"] = plainText(doc.Subtitle)
	}
	if len(doc.Badges) > 0 {
		tags := make([]map[string]any, 0, len(doc.Badges))
		for _, b := range doc.Badges {
			tags = append(tags, map[string]any{
				"tag":   "text_tag",
				"text":  plainText(b.Label),
				"color": feishuTagColor(b.Tone),
			})
		}
		header["text_tag_list"] = tags
	}

	var elements []map[string]any

	// Zone 1: Hero Verdict
	if v := strings.TrimSpace(doc.Verdict); v != "" {
		elements = append(elements, mdElement("**"+escapeMD(v)+"**"))
	}

	// Zone 2: 2-Column Metric Grid
	if len(doc.Metrics) > 0 {
		elements = append(elements, renderMetricGrid(doc.Metrics)...)
	}

	// Live Activity Pulse
	if pulse := strings.TrimSpace(doc.PulseLine); pulse != "" {
		elements = append(elements, mdElement("<font color='blue'>● "+escapeMD(pulse)+"</font>"))
	}

	// Zone 3: Stage Timeline
	if len(doc.Timeline) > 0 {
		elements = append(elements, hrElement(), mdElement(renderTimelineMD(doc.Timeline)))
	}

	// Focused Content Sections
	for _, sec := range doc.Sections {
		if sec.Heading != "" {
			elements = append(elements, hrElement(), mdElement("**"+escapeMD(sec.Heading)+"**"))
		}
		if sec.Markdown != "" {
			elements = append(elements, mdElement(sec.Markdown))
		}
		if sec.PlainText != "" {
			elements = append(elements, map[string]any{
				"tag":  "div",
				"text": plainText(sec.PlainText),
			})
		}
		for _, item := range sec.Items {
			elements = append(elements, renderBulletItem(item))
		}
	}

	// Collapsible Secondary Details
	for _, col := range doc.Collapsibles {
		if strings.TrimSpace(col.Markdown) == "" {
			continue
		}
		elements = append(elements, map[string]any{
			"tag":      "collapsible_panel",
			"expanded": col.Expanded,
			"header": map[string]any{
				"title": plainText(col.Title),
			},
			"border": map[string]any{
				"color":         "grey",
				"corner_radius": "6px",
			},
			"elements": []map[string]any{
				mdElement(col.Markdown),
			},
		})
	}

	// Zone 4: Optional Inline Form
	if doc.Form != nil {
		elements = append(elements, hrElement(), renderFormV2(*doc.Form))
	}

	// Action Dock
	for _, group := range doc.Actions {
		if len(group.Buttons) == 0 {
			continue
		}
		elements = append(elements, renderButtonGroupV2(group.Buttons))
	}

	// Audit Footer & Mobile Web Evidence Links
	var footerParts []string
	if strings.TrimSpace(doc.Footer) != "" {
		footerParts = append(footerParts, "<font color='grey'>"+escapeMD(doc.Footer)+"</font>")
	}
	if len(doc.FooterLinks) > 0 {
		var links []string
		for _, l := range doc.FooterLinks {
			if strings.TrimSpace(l.URL) != "" {
				links = append(links, fmt.Sprintf("[%s](%s)", escapeMD(l.Label), l.URL))
			}
		}
		if len(links) > 0 {
			footerParts = append(footerParts, strings.Join(links, "  ·  "))
		}
	}
	if len(footerParts) > 0 {
		elements = append(elements, hrElement(), mdElement(strings.Join(footerParts, "\n")))
	}

	return map[string]any{
		"schema": "2.0",
		"config": map[string]any{
			"update_multi": true,
			"width_mode":   "fill",
		},
		"header": header,
		"body": map[string]any{
			"direction": "vertical",
			"padding":   "12px 12px 12px 12px",
			"elements":  elements,
		},
	}
}

// MarshalCardV2 renders and JSON-encodes a CardDoc while verifying Feishu's 28KB safety limit.
func MarshalCardV2(doc mobile.CardDoc) (string, error) {
	raw, err := json.Marshal(RenderCardV2(doc))
	if err != nil {
		return "", fmt.Errorf("feishu: marshal card v2: %w", err)
	}
	if len(raw) > maxFeishuCardBytes {
		return "", fmt.Errorf("feishu: card payload %d bytes exceeds limit %d", len(raw), maxFeishuCardBytes)
	}
	return string(raw), nil
}

func renderMetricGrid(metrics []mobile.MetricItem) []map[string]any {
	var rows []map[string]any
	for i := 0; i < len(metrics); i += 2 {
		cols := []map[string]any{metricColumn(metrics[i])}
		if i+1 < len(metrics) {
			cols = append(cols, metricColumn(metrics[i+1]))
		}
		rows = append(rows, map[string]any{
			"tag":                "column_set",
			"flex_mode":          "bisect",
			"horizontal_spacing": "8px",
			"columns":            cols,
		})
	}
	return rows
}

func metricColumn(m mobile.MetricItem) map[string]any {
	val := escapeMD(m.Value)
	if m.Monospace {
		val = "`" + strings.ReplaceAll(m.Value, "`", "'") + "`"
	}
	return map[string]any{
		"tag":    "column",
		"width":  "weighted",
		"weight": 1,
		"elements": []map[string]any{
			mdElement(fmt.Sprintf("<font color='grey'>%s</font>\n%s", escapeMD(m.Label), val)),
		},
	}
}

func renderTimelineMD(steps []mobile.TimelineStep) string {
	var b strings.Builder
	b.WriteString("**声部进度**\n")
	for _, s := range steps {
		icon := "○"
		switch s.Status {
		case "done":
			icon = "●"
		case "running":
			icon = "◉"
		case "needs_fix":
			icon = "↻"
		case "blocked":
			icon = "▲"
		}
		line := fmt.Sprintf("%s **%s**", icon, escapeMD(s.Label))
		if s.Executor != "" {
			line += " · " + escapeMD(s.Executor)
		}
		if s.Duration != "" {
			line += "（" + escapeMD(s.Duration) + "）"
		}
		b.WriteString(line + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

func renderBulletItem(item mobile.BulletItem) map[string]any {
	var text strings.Builder
	text.WriteString("**" + escapeMD(item.Title) + "**")
	if item.Subtitle != "" {
		text.WriteString("\n<font color='grey'>" + escapeMD(item.Subtitle) + "</font>")
	}
	if item.Action == nil {
		return mdElement(text.String())
	}
	return map[string]any{
		"tag":                "column_set",
		"flex_mode":          "none",
		"horizontal_spacing": "8px",
		"columns": []map[string]any{
			{
				"tag":            "column",
				"width":          "weighted",
				"weight":         4,
				"vertical_align": "center",
				"elements":       []map[string]any{mdElement(text.String())},
			},
			{
				"tag":            "column",
				"width":          "auto",
				"vertical_align": "center",
				"elements":       []map[string]any{renderButtonV2(*item.Action, "")},
			},
		},
	}
}

func renderFormV2(f mobile.FormSpec) map[string]any {
	elems := make([]map[string]any, 0, len(f.Fields)+1)
	for _, field := range f.Fields {
		switch field.Kind {
		case "select":
			opts := make([]map[string]any, 0, len(field.Options))
			for _, o := range field.Options {
				opts = append(opts, map[string]any{
					"text":  plainText(o.Label),
					"value": o.Value,
				})
			}
			sel := map[string]any{
				"tag":         "select_static",
				"name":        field.Name,
				"required":    field.Required,
				"placeholder": plainText(coalesce(field.Placeholder, field.Label)),
				"options":     opts,
			}
			if field.Initial != "" {
				sel["initial_option"] = field.Initial
			}
			elems = append(elems, sel)
		default:
			inp := map[string]any{
				"tag":         "input",
				"name":        field.Name,
				"required":    field.Required,
				"label":       plainText(field.Label),
				"placeholder": plainText(field.Placeholder),
			}
			if field.Initial != "" {
				inp["default_value"] = field.Initial
			}
			if field.Kind == "multiline" {
				inp["input_type"] = "multiline_text"
			}
			if field.MaxLength > 0 {
				inp["max_length"] = field.MaxLength
			}
			elems = append(elems, inp)
		}
	}
	submitBtn := renderButtonV2(mobile.ButtonSpec{
		Label:   f.SubmitLabel,
		Style:   coalesce(f.SubmitStyle, "primary"),
		Payload: f.SubmitAction,
		Confirm: f.Confirm,
	}, f.Name+"_submit")
	submitBtn["form_action_type"] = "submit"
	elems = append(elems, submitBtn)

	return map[string]any{
		"tag":      "form",
		"name":     f.Name,
		"elements": elems,
	}
}

func renderButtonGroupV2(buttons []mobile.ButtonSpec) map[string]any {
	cols := make([]map[string]any, 0, len(buttons))
	for _, b := range buttons {
		cols = append(cols, map[string]any{
			"tag":      "column",
			"width":    "auto",
			"elements": []map[string]any{renderButtonV2(b, "")},
		})
	}
	return map[string]any{
		"tag":                "column_set",
		"flex_mode":          "flow",
		"horizontal_spacing": "8px",
		"columns":            cols,
	}
}

func renderButtonV2(b mobile.ButtonSpec, name string) map[string]any {
	btnType := "default"
	switch b.Style {
	case "primary":
		btnType = "primary"
	case "danger":
		btnType = "danger"
	}
	btn := map[string]any{
		"tag":  "button",
		"type": btnType,
		"size": "medium",
		"text": plainText(b.Label),
	}
	if name != "" {
		btn["name"] = name
	}
	if strings.TrimSpace(b.URL) != "" {
		btn["behaviors"] = []map[string]any{
			{
				"type":        "open_url",
				"default_url": b.URL,
			},
		}
	} else {
		val := make(map[string]string, len(b.Payload.Params)+1)
		maps.Copy(val, b.Payload.Params)
		if b.Payload.Action != "" {
			val["fuga_action"] = b.Payload.Action
		}
		btn["behaviors"] = []map[string]any{
			{
				"type":  "callback",
				"value": val,
			},
		}
	}
	if b.Confirm != nil {
		btn["confirm"] = map[string]any{
			"title": plainText(b.Confirm.Title),
			"text":  plainText(b.Confirm.Text),
		}
	}
	return btn
}

// feishuHeaderTemplate aligns strictly with docs/brand/BRAND.md §5.2:
// WAITING_USER pure decision = purple (not warning orange); ACCEPTED_WITH_RISKS = orange (never green).
func feishuHeaderTemplate(tone mobile.SemanticTone) string {
	switch tone {
	case mobile.ToneRunning:
		return "blue"
	case mobile.ToneAwaitingDecision:
		return "purple"
	case mobile.TonePassed:
		return "green"
	case mobile.ToneAcceptedWithRisks:
		return "orange"
	case mobile.ToneFailed:
		return "red"
	default:
		return "grey"
	}
}

func feishuTagColor(tone mobile.SemanticTone) string {
	switch tone {
	case mobile.ToneRunning:
		return "blue"
	case mobile.ToneAwaitingDecision:
		return "purple"
	case mobile.TonePassed:
		return "green"
	case mobile.ToneAcceptedWithRisks:
		return "orange"
	case mobile.ToneFailed:
		return "red"
	default:
		return "neutral"
	}
}

func plainText(s string) map[string]any {
	return map[string]any{"tag": "plain_text", "content": s}
}

func mdElement(content string) map[string]any {
	return map[string]any{"tag": "markdown", "content": content}
}

func hrElement() map[string]any {
	return map[string]any{"tag": "hr"}
}

func coalesce(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

func escapeMD(s string) string {
	replacer := strings.NewReplacer(
		"[", "\\[", "]", "\\]",
		"<", "\\<", ">", "\\>",
		"*", "\\*", "_", "\\_",
		"`", "\\`",
	)
	return replacer.Replace(s)
}
