package send

type MessageRequest struct {
	BaseRequest
	Message        string   `json:"message" form:"message"`
	ReplyMessageID *string  `json:"reply_message_id" form:"reply_message_id"`
	Mentions       []string `json:"mentions,omitempty" form:"mentions"`           // List of phone numbers/JIDs to mention (ghost mentions)
	AllowReshare   bool     `json:"allow_reshare,omitempty" form:"allow_reshare"` // status@broadcast only: let viewers reshare the status
	// WTF: add a preview card for the first link in the message. The text is
	// not changed, and the message goes out without a card if none comes quickly.
	LinkPreview bool `json:"link_preview,omitempty" form:"link_preview"`
}
