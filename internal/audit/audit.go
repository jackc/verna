package audit

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"unicode"
)

const (
	// MessageID is stable across every Verna audit event so operators can
	// select the complete audit stream without relying only on display text.
	MessageID   = "6e9f1f3b79e94fbebf89c8f72e6dfe76"
	EventSchema = "1"

	PriorityError = 3
	PriorityInfo  = 6
)

type Phase string

const (
	PhaseStarted  Phase = "started"
	PhaseFinished Phase = "finished"
)

type Outcome string

const (
	OutcomeSuccess  Outcome = "success"
	OutcomeFailure  Outcome = "failure"
	OutcomeCanceled Outcome = "canceled"
)

// Event is one native journald record. Details must contain only deliberately
// selected, non-secret values. It is encoded as deterministic, single-line
// JSON rather than as a collection of dynamically named journal fields.
type Event struct {
	OperationID         string
	Action              string
	Phase               Phase
	Outcome             Outcome
	Actor               string
	ClientUsername      string
	Version             string
	App                 string
	StateRevisionBefore *uint64
	StateRevisionAfter  *uint64
	Details             map[string]any
}

type Remote interface {
	RunWithInput(string, io.Reader) (string, error)
}

type Writer struct {
	remote Remote
}

func NewWriter(remote Remote) *Writer {
	return &Writer{remote: remote}
}

// Write sends the journal export-style record on stdin to a fixed remote
// command. No event value is interpolated into a shell command.
func (w *Writer) Write(event Event) error {
	if w == nil || w.remote == nil {
		return fmt.Errorf("audit remote is required")
	}
	encoded, err := Encode(event)
	if err != nil {
		return err
	}
	if _, err := w.remote.RunWithInput("logger --journald", bytes.NewReader(encoded)); err != nil {
		return fmt.Errorf("writing journald audit event: %w", err)
	}
	return nil
}

func NewOperationID() (string, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", fmt.Errorf("generating operation ID: %w", err)
	}
	// RFC 4122 version 4, variant 1.
	id[6] = (id[6] & 0x0f) | 0x40
	id[8] = (id[8] & 0x3f) | 0x80
	raw := hex.EncodeToString(id[:])
	return raw[0:8] + "-" + raw[8:12] + "-" + raw[12:16] + "-" +
		raw[16:20] + "-" + raw[20:32], nil
}

func ValidateActor(actor string) error {
	if strings.TrimSpace(actor) == "" {
		return fmt.Errorf("actor cannot be empty")
	}
	for _, r := range actor {
		if unicode.IsControl(r) {
			return fmt.Errorf("actor cannot contain control characters")
		}
	}
	return nil
}

func Encode(event Event) ([]byte, error) {
	if event.OperationID == "" {
		return nil, fmt.Errorf("audit operation ID is required")
	}
	if event.Action == "" {
		return nil, fmt.Errorf("audit action is required")
	}
	if event.Phase != PhaseStarted && event.Phase != PhaseFinished {
		return nil, fmt.Errorf("invalid audit phase %q", event.Phase)
	}
	if event.Phase == PhaseStarted && event.Outcome != "" {
		return nil, fmt.Errorf("started audit event cannot have an outcome")
	}
	if event.Phase == PhaseFinished &&
		event.Outcome != OutcomeSuccess &&
		event.Outcome != OutcomeFailure &&
		event.Outcome != OutcomeCanceled {
		return nil, fmt.Errorf("invalid audit outcome %q", event.Outcome)
	}
	if err := ValidateActor(event.Actor); err != nil {
		return nil, err
	}

	priority := PriorityInfo
	if event.Outcome == OutcomeFailure {
		priority = PriorityError
	}

	fields := [][2]string{
		{"SYSLOG_IDENTIFIER", "verna"},
		{"MESSAGE_ID", MessageID},
		{"MESSAGE", fmt.Sprintf("Verna %s %s", event.Action, event.Phase)},
		{"PRIORITY", fmt.Sprintf("%d", priority)},
		{"VERNA_EVENT_SCHEMA", EventSchema},
		{"VERNA_OPERATION_ID", event.OperationID},
		{"VERNA_ACTION", event.Action},
		{"VERNA_PHASE", string(event.Phase)},
	}
	if event.Outcome != "" {
		fields = append(fields, [2]string{"VERNA_OUTCOME", string(event.Outcome)})
	}
	fields = append(fields,
		[2]string{"VERNA_ACTOR", event.Actor},
		[2]string{"VERNA_CLIENT_USERNAME", event.ClientUsername},
		[2]string{"VERNA_VERSION", event.Version},
	)
	if event.App != "" {
		fields = append(fields, [2]string{"VERNA_APP", event.App})
	}
	if event.StateRevisionBefore != nil {
		fields = append(fields, [2]string{
			"VERNA_STATE_REVISION_BEFORE",
			fmt.Sprintf("%d", *event.StateRevisionBefore),
		})
	}
	if event.StateRevisionAfter != nil {
		fields = append(fields, [2]string{
			"VERNA_STATE_REVISION_AFTER",
			fmt.Sprintf("%d", *event.StateRevisionAfter),
		})
	}
	if len(event.Details) > 0 {
		details, err := marshalDetails(event.Details)
		if err != nil {
			return nil, err
		}
		fields = append(fields, [2]string{"VERNA_DETAILS", string(details)})
	}

	var encoded bytes.Buffer
	for _, field := range fields {
		if err := validateField(field[0], field[1]); err != nil {
			return nil, err
		}
		encoded.WriteString(field[0])
		encoded.WriteByte('=')
		encoded.WriteString(field[1])
		encoded.WriteByte('\n')
	}
	return encoded.Bytes(), nil
}

func marshalDetails(details map[string]any) ([]byte, error) {
	// encoding/json sorts map keys recursively, which keeps the details field
	// stable for identical input.
	data, err := json.Marshal(details)
	if err != nil {
		return nil, fmt.Errorf("encoding audit details: %w", err)
	}
	return data, nil
}

func validateField(name, value string) error {
	if name == "" || strings.ContainsAny(name, "=\r\n\x00") {
		return fmt.Errorf("invalid journal field name %q", name)
	}
	if strings.ContainsAny(value, "\r\n\x00") {
		return fmt.Errorf("journal field %s must be single-line and NUL-free", name)
	}
	for _, r := range value {
		if unicode.IsControl(r) {
			return fmt.Errorf("journal field %s cannot contain control characters", name)
		}
	}
	return nil
}
