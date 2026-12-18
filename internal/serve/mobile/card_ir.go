package mobile

// CardKind classifies the semantic purpose of a rendered IM doorbell card.
type CardKind string

const (
	CardKindAlert    CardKind = "alert"
	CardKindDelivery CardKind = "delivery"
	CardKindConfirm  CardKind = "confirm"
	CardKindPortal   CardKind = "portal"
)

// SemanticTone follows docs/brand/BRAND.md §5.2 status color semantics.
type SemanticTone string

const (
	ToneNeutral           SemanticTone = "neutral"
	ToneRunning           SemanticTone = "running"
	ToneAwaitingDecision  SemanticTone = "awaiting_decision"
	TonePassed            SemanticTone = "passed"
	ToneAcceptedWithRisks SemanticTone = "accepted_with_risks"
	ToneFailed            SemanticTone = "failed"
)

// StatusBadge renders an independent semantic pill (task_status and quality_status).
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

// BulletItem is a structured list entry (e.g. blocking finding or ignored risk).
type BulletItem struct {
	Title    string
	Subtitle string
	Badge    *StatusBadge
}

// CardSection is one structured content block inside the card body.
type CardSection struct {
	Heading   string
	Markdown  string
	PlainText string
	Items     []BulletItem
}

// ConfirmSpec describes a secondary confirmation dialog for local-write or cancel shortcuts.
type ConfirmSpec struct {
	Title string
	Text  string
}

// ActionPayload carries a structured callback action name and string parameters.
type ActionPayload struct {
	Action string
	Params map[string]string
}

// ButtonSpec describes one interactive callback button or deep-link button.
type ButtonSpec struct {
	Label   string
	Style   string // "primary" | "default" | "danger"
	Payload ActionPayload
	URL     string
	Confirm *ConfirmSpec
}

// ActionGroup represents one horizontal row of buttons.
type ActionGroup struct {
	Buttons []ButtonSpec
}

// FooterLink renders an auxiliary Mobile PWA deep link.
type FooterLink struct {
	Label string
	URL   string
}

// CardDoc is the platform-agnostic compact IM doorbell card representation.
type CardDoc struct {
	Kind        CardKind
	Tone        SemanticTone
	Title       string
	Subtitle    string
	Badges      []StatusBadge
	Verdict     string
	Metrics     []MetricItem
	Sections    []CardSection
	Actions     []ActionGroup
	Footer      string
	FooterLinks []FooterLink
}
