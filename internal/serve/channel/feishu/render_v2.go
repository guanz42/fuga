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

	if v := strings.TrimSpace(doc.Verdict); v != "" {
		elements = append(elements, mdElement("**"+escapeMD(v)+"**"))
	}

	if len(doc.Metrics) > 0 {
		elements = append(elements, renderMetricGrid(doc.Metrics)...)
	}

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

	for _, group := range doc.Actions {
		if len(group.Buttons) == 0 {
			continue
		}
		elements = append(elements, hrElement(), renderButtonGroupV2(group.Buttons))
	}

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

func renderBulletItem(item mobile.BulletItem) map[string]any {
	var text strings.Builder
	text.WriteString("**" + escapeMD(item.Title) + "**")
	if item.Subtitle != "" {
		text.WriteString("\n<font color='grey'>" + escapeMD(item.Subtitle) + "</font>")
	}
	return mdElement(text.String())
}

func renderButtonGroupV2(buttons []mobile.ButtonSpec) map[string]any {
	cols := make([]map[string]any, 0, len(buttons))
	for _, b := range buttons {
		cols = append(cols, map[string]any{
			"tag":      "column",
			"width":    "auto",
			"elements": []map[string]any{renderButtonV2(b)},
		})
	}
	return map[string]any{
		"tag":                "column_set",
		"flex_mode":          "flow",
		"horizontal_spacing": "8px",
		"columns":            cols,
	}
}

func renderButtonV2(b mobile.ButtonSpec) map[string]any {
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

func escapeMD(s string) string {
	replacer := strings.NewReplacer(
		"[", "\\[", "]", "\\]",
		"<", "\\<", ">", "\\>",
		"*", "\\*", "_", "\\_",
		"`", "\\`",
	)
	return replacer.Replace(s)
}
