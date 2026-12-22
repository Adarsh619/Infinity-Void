package rls

import (
	"bytes"

	rlsv3 "github.com/envoyproxy/go-control-plane/envoy/service/ratelimit/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/encoding"
	"google.golang.org/grpc/mem"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

// maxRequestBytes fits 64 descriptors that each repeat a header of Envoy's
// maximum default size (60 KiB). A smaller cap lets clients past their limits.
const maxRequestBytes = 4 << 20

// ServerOptions are the gRPC settings Service must be served with. Envoy lets
// a request through when the call fails, so nothing a client can put in a
// descriptor value may make it fail.
func ServerOptions() []grpc.ServerOption {
	return []grpc.ServerOption{
		grpc.MaxRecvMsgSize(maxRequestBytes),
		grpc.ForceServerCodecV2(lenientCodec{encoding.GetCodecV2("proto")}),
	}
}

// lenientCodec accepts rate-limit requests with invalid UTF-8 in descriptor
// entries. Envoy forwards header bytes as they are; Go's decoder refuses them.
type lenientCodec struct{ encoding.CodecV2 }

func (c lenientCodec) Unmarshal(data mem.BufferSlice, v any) error {
	err := c.CodecV2.Unmarshal(data, v)
	req, ok := v.(*rlsv3.RateLimitRequest)
	if err == nil || !ok {
		return err
	}
	// RateLimitRequest.descriptors = 2, RateLimitDescriptor.entries = 1.
	return proto.Unmarshal(fixUTF8(data.Materialize(), 2, 1), req)
}

// fixUTF8 follows the field numbers in path through nested messages in b, and
// replaces invalid UTF-8 in every string field of the innermost one. Malformed
// input is passed on for the real decoder to reject.
func fixUTF8(b []byte, path ...protowire.Number) []byte {
	var out []byte
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeField(b)
		if n < 0 {
			return append(out, b...)
		}
		field := b[:n]
		b = b[n:]
		if typ == protowire.BytesType && (len(path) == 0 || num == path[0]) {
			_, _, tag := protowire.ConsumeTag(field)
			val, _ := protowire.ConsumeBytes(field[tag:])
			if len(path) == 0 {
				val = bytes.ToValidUTF8(val, []byte("\uFFFD"))
			} else {
				val = fixUTF8(val, path[1:]...)
			}
			field = protowire.AppendBytes(protowire.AppendTag(nil, num, typ), val)
		}
		out = append(out, field...)
	}
	return out
}
