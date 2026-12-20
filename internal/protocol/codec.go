package protocol

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"math"
)

type Reader struct {
	data []byte
	off  int
}

func NewReader(data []byte) *Reader {
	return &Reader{data: data}
}

func (r *Reader) Byte() (byte, error) {
	if r.off+1 > len(r.data) {
		return 0, io.ErrUnexpectedEOF
	}
	value := r.data[r.off]
	r.off++
	return value, nil
}

func (r *Reader) Bool() (bool, error) {
	value, err := r.Byte()
	return value != 0, err
}

func (r *Reader) Int32() (int32, error) {
	if r.off+4 > len(r.data) {
		return 0, io.ErrUnexpectedEOF
	}
	value := int32(binary.BigEndian.Uint32(r.data[r.off : r.off+4]))
	r.off += 4
	return value, nil
}

func (r *Reader) Int64() (int64, error) {
	if r.off+8 > len(r.data) {
		return 0, io.ErrUnexpectedEOF
	}
	value := int64(binary.BigEndian.Uint64(r.data[r.off : r.off+8]))
	r.off += 8
	return value, nil
}

func (r *Reader) Float32() (float32, error) {
	value, err := r.Int32()
	if err != nil {
		return 0, err
	}
	return math.Float32frombits(uint32(value)), nil
}

func (r *Reader) Skip(n int) error {
	if r.off+n > len(r.data) {
		return io.ErrUnexpectedEOF
	}
	r.off += n
	return nil
}

func (r *Reader) String() (string, error) {
	if r.off+2 > len(r.data) {
		return "", io.ErrUnexpectedEOF
	}
	size := int(binary.BigEndian.Uint16(r.data[r.off : r.off+2]))
	r.off += 2
	if r.off+size > len(r.data) {
		return "", io.ErrUnexpectedEOF
	}
	value, err := decodeJavaUTF(r.data[r.off : r.off+size])
	if err != nil {
		return "", err
	}
	r.off += size
	return value, nil
}

func (r *Reader) MaybeString() (string, error) {
	present, err := r.Bool()
	if err != nil {
		return "", err
	}
	if !present {
		return "", nil
	}
	return r.String()
}

type Writer struct {
	buf bytes.Buffer
}

func NewWriter() *Writer {
	return &Writer{}
}

func (w *Writer) Bytes() []byte {
	return w.buf.Bytes()
}

func (w *Writer) Packet(packetType int32) Packet {
	body := append([]byte(nil), w.buf.Bytes()...)
	return Packet{Type: packetType, Body: body}
}

func (w *Writer) Byte(value byte) {
	w.buf.WriteByte(value)
}

func (w *Writer) Bool(value bool) {
	if value {
		w.buf.WriteByte(1)
		return
	}
	w.buf.WriteByte(0)
}

func (w *Writer) Int32(value int32) {
	var buf [4]byte
	binary.BigEndian.PutUint32(buf[:], uint32(value))
	w.buf.Write(buf[:])
}

func (w *Writer) Int64(value int64) {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], uint64(value))
	w.buf.Write(buf[:])
}

func (w *Writer) Float32(value float32) {
	w.Int32(int32(math.Float32bits(value)))
}

func (w *Writer) Raw(value []byte) {
	w.buf.Write(value)
}

func (w *Writer) String(value string) error {
	payload, err := appendJavaUTF(nil, value)
	if err != nil {
		return err
	}
	w.buf.Write(payload)
	return nil
}

func (w *Writer) MaybeString(value string) error {
	if value == "" {
		w.Bool(false)
		return nil
	}
	w.Bool(true)
	return w.String(value)
}

// EncodeChat generates a CHAT (141) packet. The layout must match the game
// engine's ChatMessagePacket field-for-field (upstream netconnectprotocol):
//
//	string msg, byte version (3), isString sendBy, int team, int team.
//
// Clients parse these fields strictly in order; a missing version byte or
// sender shifts every later read, and the client's readUTF runs past the end
// of the packet body, killing the receive worker and dropping the connection
// (observed live: /goto replies severed every session before the fix).
func EncodeChat(from, message string) (Packet, error) {
	w := NewWriter()
	if err := w.String(message); err != nil {
		return Packet{}, err
	}
	w.Byte(3)
	if err := w.MaybeString(from); err != nil {
		return Packet{}, err
	}
	w.Int32(-1)
	w.Int32(-1)
	return w.Packet(TypeChatBroadcast), nil
}

func EncodeSystemMessage(message string) (Packet, error) {
	return EncodeChat("SERVER", message)
}

func DecodeChatReceive(body []byte) (string, error) {
	r := NewReader(body)
	return r.String()
}

type registrationFields struct {
	name, playerID                     string
	nameStart, nameEnd, idStart, idEnd int
}

func readRegistration(body []byte) (f registrationFields, err error) {
	r := NewReader(body)
	if _, err = r.String(); err != nil {
		return f, err
	}
	if err = r.Skip(12); err != nil {
		return f, err
	}
	f.nameStart = r.off
	if f.name, err = r.String(); err != nil {
		return f, err
	}
	f.nameEnd = r.off
	if _, err = r.MaybeString(); err != nil {
		return f, err
	}
	if _, err = r.String(); err != nil {
		return f, err
	}
	f.idStart = r.off
	f.playerID, err = r.String()
	f.idEnd = r.off
	return f, err
}

func DecodeRegister(body []byte) (name, playerID string, err error) {
	f, err := readRegistration(body)
	return f.name, f.playerID, err
}

// WithRegisterIdentity preserves every field except the native display name and ID.
func WithRegisterIdentity(packet Packet, name, playerID string) (Packet, error) {
	if packet.Type != TypeRegisterPlayer {
		return Packet{}, fmt.Errorf("expected registration packet")
	}
	f, err := readRegistration(packet.Body)
	if err != nil {
		return Packet{}, err
	}
	w := NewWriter()
	w.Raw(packet.Body[:f.nameStart])
	if err := w.String(name); err != nil {
		return Packet{}, err
	}
	w.Raw(packet.Body[f.nameEnd:f.idStart])
	if err := w.String(playerID); err != nil {
		return Packet{}, err
	}
	w.Raw(packet.Body[f.idEnd:])
	return w.Packet(packet.Type), nil
}

type PreregisterInfo struct {
	PacketVersion int32
	ClientVersion int32
	Query         string
	PlayerName    string
}

// DecodePreregisterServerUUID reads the identity value used by RW build 176.
// Packet version 1 and later carry the native server UUID after the server name.
func DecodePreregisterServerUUID(body []byte) (string, error) {
	r := NewReader(body)
	if _, err := r.String(); err != nil {
		return "", err
	}
	version, err := r.Int32()
	if err != nil {
		return "", err
	}
	if version < 1 {
		return "", fmt.Errorf("preregistration response has no server UUID")
	}
	if err := r.Skip(8); err != nil {
		return "", err
	}
	if _, err := r.String(); err != nil {
		return "", err
	}
	return r.String()
}

func DecodePreregister(body []byte) (PreregisterInfo, error) {
	r := NewReader(body)
	var info PreregisterInfo
	if _, err := r.String(); err != nil {
		return info, err
	}
	packetVersion, err := r.Int32()
	if err != nil {
		return info, err
	}
	info.PacketVersion = packetVersion
	clientVersion, err := r.Int32()
	if err != nil {
		return info, err
	}
	info.ClientVersion = clientVersion
	if packetVersion >= 1 {
		if err := r.Skip(4); err != nil {
			return info, err
		}
	}
	if packetVersion >= 2 {
		query, err := r.MaybeString()
		if err != nil {
			return info, err
		}
		info.Query = query
	}
	if packetVersion >= 3 {
		playerName, err := r.String()
		if err != nil {
			return info, err
		}
		info.PlayerName = playerName
	}
	return info, nil
}

// WithPreregisterQuery replaces only the optional query field. Later fields
// and client-specific extensions remain intact.
func WithPreregisterQuery(packet Packet, code string) (Packet, error) {
	r := NewReader(packet.Body)
	if _, err := r.String(); err != nil {
		return Packet{}, err
	}
	version, err := r.Int32()
	if err != nil {
		return Packet{}, err
	}
	if packet.Type != TypePreregisterReceive || version < 2 {
		return Packet{}, fmt.Errorf("preregister packet does not support a room query")
	}
	if err := r.Skip(8); err != nil {
		return Packet{}, err
	}
	start := r.off
	if _, err := r.MaybeString(); err != nil {
		return Packet{}, err
	}
	w := NewWriter()
	w.Raw(packet.Body[:start])
	if code == "" {
		w.Bool(false)
	} else {
		w.Bool(true)
		if err := w.String(code); err != nil {
			return Packet{}, err
		}
	}
	w.Raw(packet.Body[r.off:])
	return w.Packet(packet.Type), nil
}

// EncodeSessionInvitationState builds the negotiated extension packet. The
// caller provides a single already validated UTF-8 JSON object of at most 1 KiB.
func EncodeSessionInvitationState(body []byte) (Packet, error) {
	if len(body) == 0 || len(body) > 1024 {
		return Packet{}, fmt.Errorf("session invitation state exceeds limit")
	}
	return Packet{Type: TypeSessionInvitationState, Body: append([]byte(nil), body...)}, nil
}

func RequireNoError(err error) {
	if err != nil {
		panic(fmt.Sprintf("protocol encode failed: %v", err))
	}
}

// EncodeKick generates a KICK packet with a reason string.
func EncodeKick(reason string) Packet {
	w := NewWriter()
	RequireNoError(w.String(reason))
	return w.Packet(TypeKick)
}

// EncodeInputPrompt generates the native Rusted Warfare input-dialog packet
// used by the relay protocol. The vanilla client displays the prompt and
// submits the field contents in TypeRelayServerTypeReply (118).
func EncodeInputPrompt(message string) (Packet, error) {
	return EncodeInputPromptWithID(5, message)
}

func EncodeInputPromptWithID(id int32, message string) (Packet, error) {
	w := NewWriter()
	w.Byte(1)
	w.Int32(id)
	if err := w.String(message); err != nil {
		return Packet{}, err
	}
	return w.Packet(TypeRelayServerType), nil
}

// DecodeInputPromptReply decodes the text returned by the game's native
// input dialog. The first five bytes are relay protocol metadata.
func DecodeInputPromptReply(body []byte) (string, error) {
	r := NewReader(body)
	if err := r.Skip(5); err != nil {
		return "", err
	}
	return r.String()
}

func InputPromptReplyID(body []byte) (int32, error) {
	r := NewReader(body)
	if err := r.Skip(1); err != nil {
		return 0, err
	}
	return r.Int32()
}

// EncodeReconnect generates a PACKET_RECONNECT_TO (178) packet steering the
// client to reconnect to the given "host:port". The body layout matches the
// upstream fromRelayJumpsToAnotherServerInternalPacket exactly:
// byte(0) msg-count, int(3) version, bool(false) debug, int(1) for, string target.
// The target is a Cascade jump port, never a backend's real address.
func EncodeReconnect(target string) Packet {
	w := NewWriter()
	w.Byte(0)
	w.Int32(3)
	w.Bool(false)
	w.Int32(1)
	RequireNoError(w.String(target))
	return w.Packet(TypeReconnectTo)
}
