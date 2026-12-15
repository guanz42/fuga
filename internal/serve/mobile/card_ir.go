package mobile

// CardKind classifies the semantic purpose of a rendered card.
type CardKind string

const (
	CardKindProgress     CardKind = "progress"
	CardKindAlert        CardKind = "alert"
	CardKindDetail       CardKind = "detail"
	CardKindList         CardKind = "list"
	CardKindCreate       CardKind = "create"
	CardKindDiscussion   CardKind = "discussion"
	CardKindDesignChat   CardKind = "design_chat"
	CardKindPreview      CardKind = "preview"
	CardKindDelivery     CardKind = "delivery"
	CardKindConfirm      CardKind = "confirm"
	CardKindWizard       CardKind = "wizard"
	CardKindResult       CardKind = "result"
)

// SemanticTone follows docs/brand/BRAND.md §5.2 status color semantics.
// Task status and quality status remain visually independent.
type SemanticTone string

const (
	ToneNeutral           SemanticTone = "neutral"
	ToneRunning           SemanticTone = "running"
	ToneAwaitingDecision  SemanticTone = "awaiting_decision"
	TonePassed            SemanticTone = "passed"
	ToneAcceptedWithRisks SemanticTone = "accepted_with_risks"
	ToneFailed            SemanticTone = "failed"
)

// StatusBadge renders an independent semantic pill (e.g. task_status and quality_status).
type StatusBadge struct {
	Label string
	Tone  SemanticTone
}

// MetricItem is one key-value cell in the 2-column metric grid.
type MetricItem struct {
	Label     string
	Value     string
	Monospace bool
}

// TimelineStep represents one stage on the multi-voice workflow track.
type TimelineStep struct {
	Stage    string
	Label    string
	Status   string // "done" | "running" | "needs_fix" | "blocked" | "pending"
	Executor string
	Duration string
}

// BulletItem is a structured list entry (task row, blocking finding, ignored risk, etc.).
type BulletItem struct {
	Title    string
	Subtitle string
	Badge    *StatusBadge
	Action   *ButtonSpec
}

// CardSection is one structured content block inside the card body.
type CardSection struct {
	Heading   string
	Markdown  string
	PlainText string
	Items     []BulletItem
}

// CollapsibleBlock holds secondary details collapsed by default on rich card platforms.
type CollapsibleBlock struct {
	Title    string
	Markdown string
	Expanded bool
}

// SelectOption represents a choice in a select dropdown or micro-wizard step.
type SelectOption struct {
	Label string
	Value string
}

// FormField describes one input field in a FormSpec.
type FormField struct {
	Name        string
	Kind        string // "select" | "text" | "multiline"
	Label       string
	Placeholder string
	Initial     string
	Required    bool
	MaxLength   int
	Options     []SelectOption
}

// ConfirmSpec describes a destructive or local-write confirmation prompt.
type ConfirmSpec struct {
	Title string
	Text  string
}

// ActionPayload carries a structured callback action name and string parameters.
type ActionPayload struct {
	Action string
	Params map[string]string
}

// ButtonSpec describes one interactive button or external link button.
type ButtonSpec struct {
	Label   string
	Style   string // "primary" | "default" | "danger"
	Payload ActionPayload
	URL     string
	Confirm *ConfirmSpec
}

// FormSpec describes an interactive form attached to a CardDoc.
// Platforms with InlineForm render it inline; others convert it via CapabilityAdapter.
type FormSpec struct {
	Name         string
	SubmitLabel  string
	SubmitStyle  string
	SubmitAction ActionPayload
	Confirm      *ConfirmSpec
	Fields       []FormField
}

// ActionGroup represents one horizontal row of buttons.
type ActionGroup struct {
	Buttons []ButtonSpec
}

// FooterLink renders an external evidence link (e.g. Mobile Web Diff / Design / Stream).
type FooterLink struct {
	Label string
	URL   string
}

// CardDoc is the platform-agnostic four-zone commercial card representation:
//   Zone 1: Header (Title + Subtitle + dual-axis Badges + SemanticTone) & Hero Verdict
//   Zone 2: 2x2 Metric Grid & Live Activity Pulse
//   Zone 3: Stage Timeline, Focused Sections & Collapsible Secondary Details
//   Zone 4: Optional Form, Restrained Action Dock & Audit Footer
type CardDoc struct {
	Kind         CardKind
	Tone         SemanticTone
	Title        string
	Subtitle     string
	Badges       []StatusBadge
	Verdict      string
	Metrics      []MetricItem
	PulseLine    string
	Timeline     []TimelineStep
	Sections     []CardSection
	Collapsibles []CollapsibleBlock
	Form         *FormSpec
	Actions      []ActionGroup
	Footer       string
	FooterLinks  []FooterLink
}
