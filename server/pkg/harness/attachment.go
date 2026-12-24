package harness

import "strings"

const (
	AttachmentInput    = "input"
	AttachmentDownload = "download"
	MaxInlineTextBytes = 64 << 10
)

type AttachmentRequest struct {
	Claim Claim  `json:"claim"`
	ID    string `json:"id"`
	Mode  string `json:"mode,omitempty"`
}

type Attachment struct {
	ID           string `json:"id"`
	Filename     string `json:"filename"`
	ContentType  string `json:"content_type"`
	Data         []byte `json:"data,omitempty"`
	DownloadOnly bool   `json:"download_only,omitempty"`
}

func InlineTextType(contentType string) bool {
	return strings.HasPrefix(contentType, "text/") || contentType == "application/json" || contentType == "application/xml"
}
