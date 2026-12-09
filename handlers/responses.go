package handlers

// Response construction helpers for the handler dispatch refactor (Option A).
//
// These name the two synchronous acknowledgement shapes the dispatcher returns
// today, so the response contract is explicit and duplicated literals can be
// replaced without changing behaviour:
//
//   - syncReply:      Type 4 (CHANNEL_MESSAGE_WITH_SOURCE), visible to the channel.
//   - ephemeralReply: Type 4 with flags 64, visible only to the invoking user.
//
// The deferred acknowledgement (Type 5) and the ownership/handoff contract are
// intentionally NOT introduced here; they require the dispatcher in
// handlers/handlers.go, which is owned by the in-flight favorites branch (#150)
// and will be wired after it lands.

// syncReply builds a synchronous, channel-visible (Type 4) reply.
func syncReply(content string) Response {
	return Response{
		Type: 4,
		Data: ResponseData{
			Content: content,
		},
	}
}

// ephemeralReply builds a synchronous, ephemeral (Type 4, flags 64) reply.
func ephemeralReply(content string) Response {
	return Response{
		Type: 4,
		Data: ResponseData{
			Content: content,
			Flags:   64,
		},
	}
}
