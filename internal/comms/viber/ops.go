package viber

// Protocol op names, taken from the Viber desktop binary's C<Op>Msg /
// C<Op>ReplyMsg serializer families (the full 308-op inventory lives in
// VIBER-RCS-OPS.md). The MVP set below covers pairing, messaging, sync and
// groups per VIBER-SPEC.md phase A; add ops here as the client grows.
const (
	// Auth & pairing.
	OpClientTokenRequest = "ClientTokenRequest"
	OpClientTokenReply   = "ClientTokenReply"
	OpAuthenticateApp    = "AuthenticateApp"
	OpQrCodeUrl          = "QrCodeUrl"
	OpQrCodeExpired      = "QrCodeExpired"
	OpPairSuccess        = "PairSuccess"

	// Messaging.
	OpMessageReceived      = "MessageReceived"
	OpGroupMessageReceived = "GroupMessageReceived"
	OpSendMessage          = "SendMessage"
	OpGetHistory           = "GetHistory"
	OpGetDownloadDetails   = "GetDownloadDetails"

	// Sync & contacts.
	OpConversationSynched = "ConversationSynched"
	OpRegisteredContacts  = "RegisteredContacts"
	OpGetBlockList        = "GetBlockList"
	OpChangeSettings      = "ChangeSettings"

	// Groups & communities.
	OpCreateGroup     = "CreateGroup"
	OpGroupAddMembers = "GroupAddMembers"
	OpRecoverGroups   = "RecoverGroups"
	OpGetGroupInfo    = "GetGroupInfo"
	OpGroupSynched    = "GroupSynched"
)
