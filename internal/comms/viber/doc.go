// Package viber is the in-process Viber transport: a full RCS-protocol client
// speaking to Viber's own gateway on the owner's personal account, using the
// same linked-device model as WhatsApp (pair by QR, session token persisted).
// It implements comms/transport.Transport so the hub treats Viber exactly like
// Telegram or WhatsApp: sends route by address, inbound messages fan into the
// shared channel, and read/unread/mark_read are served from a local store.
//
// Protocol provenance (reverse-engineered from the Viber 21.8 Linux desktop
// package, see VIBER-SPEC.md and VIBER-RCS-OPS.md in the Zcoms workspace):
//   - The desktop binary serializes ops as C++ C<Op>Msg/C<Op>ReplyMsg structs
//     over a custom binary wire format — not JSON, not protobuf. The codec
//     here (codec.go) is the documented seam: op name + seq + JSON payload
//     behind a 4-byte big-endian length prefix. Phase A of the spec pins the
//     byte-exact encoding from a live capture; swapping it in touches nothing
//     above Client.
//   - Auth chain: ClientTokenRequest → ClientTokenReply, with QR device
//     pairing (QrCodeUrl / QrCodeExpired / PairSuccess pushes) when no valid
//     device token exists.
//   - Gateway: chats.viber.com is the main RCS endpoint (the desktop also
//     resolves media.api.viber.com, content.cdn.viber.com and friends for
//     file transfer; MVP inlines file payloads and upgrades in Phase B).
package viber
