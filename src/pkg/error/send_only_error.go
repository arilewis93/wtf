package error

import "net/http"

// SendOnlyError is a request refused because of a number's "send only"
// setting. Its code lets another app tell the cases apart.
type SendOnlyError struct {
	code    string
	message string
}

func (e SendOnlyError) Error() string { return e.message }

// ErrCode will return the error code based on the error data type
func (e SendOnlyError) ErrCode() string { return e.code }

// StatusCode will return the HTTP status code based on the error data type
func (e SendOnlyError) StatusCode() int { return http.StatusConflict }

var (
	// ErrSendOnly answers every read of what a send-only number said or was sent.
	ErrSendOnly = SendOnlyError{"SEND_ONLY", "This number is send only: its chats, messages and media are not kept here."}
	// ErrSendOnlyWhoseMessage answers reacting to or deleting a message that may be somebody else's.
	ErrSendOnlyWhoseMessage = SendOnlyError{"SEND_ONLY", "This number is send only, so it isn't known here who sent that message. Give its sender."}
	// ErrSendOnlyNotOwnMessage answers editing a message the number is not known to have sent.
	ErrSendOnlyNotOwnMessage = SendOnlyError{"SEND_ONLY", "This number is send only, so only a message it sent from here in the last three days can be edited."}
	// ErrSendOnlyConfirmDelete answers turning it on while something is stored, until the caller confirms.
	ErrSendOnlyConfirmDelete = SendOnlyError{"SEND_ONLY_CONFIRM_DELETE", "Turning on send only deletes the messages, chats and media stored here for this number. Nothing has changed yet. Send confirm_delete: true to go ahead."}
	// ErrSendOnlyServiceNumber answers making the sign-in number send only, and the reverse.
	ErrSendOnlyServiceNumber = SendOnlyError{"SEND_ONLY_SERVICE_NUMBER", "The sign-in number can't be send only: it has to receive sign-in messages."}
	// ErrSendOnlyNumberInUse answers a change to a number that another account has linked as well.
	ErrSendOnlyNumberInUse = SendOnlyError{"SEND_ONLY_NUMBER_IN_USE", "This number is also linked to another account, so nothing has changed."}
)
