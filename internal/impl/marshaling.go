package impl

import (
	"fmt"

	"github.com/relab/gorums/internal/stream"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

// MarshalRequest marshals msg as a request for method. It returns an error if the
// proto registry does not hold the method, or if msg does not match the method's
// input type. The type check is necessary, because the bytes of another message
// type can decode as the input type with wrong field values.
func MarshalRequest(method string, msg proto.Message) ([]byte, error) {
	desc, err := methodDescriptor(method)
	if err != nil {
		return nil, err
	}
	if got, want := proto.MessageName(msg), desc.Input().FullName(); got != want {
		return nil, fmt.Errorf("gorums: marshaling request: message type is %q, but %s takes %q", got, method, want)
	}
	payload, err := proto.Marshal(msg)
	if err != nil {
		return nil, fmt.Errorf("gorums: marshaling request: %w", err)
	}
	return payload, nil
}

// UnmarshalRequest unmarshals the request proto message from the message.
// It uses the method name in the message to look up the Input type from the proto registry.
func UnmarshalRequest(in *stream.Message) (proto.Message, error) {
	return unmarshal(in, protoreflect.MethodDescriptor.Input, "request")
}

// unmarshalResponse unmarshals the response proto message from the message.
// It uses the method name in the message to look up the Output type from the proto registry.
func unmarshalResponse(out *stream.Message) (proto.Message, error) {
	return unmarshal(out, protoreflect.MethodDescriptor.Output, "response")
}

// methodDescriptor returns the descriptor of method from the proto registry. A
// peer or the application supplies the method name, so the registry might not
// hold the name.
func methodDescriptor(method string) (protoreflect.MethodDescriptor, error) {
	desc, err := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(method))
	if err != nil {
		// The init function in the .pb.go file that protoc-gen-go generates
		// for the proto file declaring the service registers the method
		// descriptor in protoregistry.GlobalFiles. A proto file with only a
		// service and no messages still needs that file. Nothing at compile
		// time requires it, so when it is missing or not linked into the
		// binary, the failure appears here, at run time.
		// See https://github.com/relab/gorums/issues/212.
		return nil, fmt.Errorf("gorums: finding method descriptor for %s: %w; check that the .pb.go file declaring the service is linked into the binary", method, err)
	}
	methodDesc, ok := desc.(protoreflect.MethodDescriptor)
	if !ok {
		return nil, fmt.Errorf("gorums: %s is not a method", method)
	}
	return methodDesc, nil
}

// unmarshal unmarshals the payload of msg into a new message. The msgDesc
// function selects the message type from the descriptor of the method that msg
// names. The kind names the message in errors.
func unmarshal(msg *stream.Message, msgDesc func(protoreflect.MethodDescriptor) protoreflect.MessageDescriptor, kind string) (proto.Message, error) {
	methodDesc, err := methodDescriptor(msg.GetMethod())
	if err != nil {
		return nil, err
	}
	name := msgDesc(methodDesc).FullName()
	msgType, err := protoregistry.GlobalTypes.FindMessageByName(name)
	if err != nil {
		return nil, fmt.Errorf("gorums: finding message type %s: %w", name, err)
	}
	m := msgType.New().Interface()
	if payload := msg.GetPayload(); len(payload) > 0 {
		if err := proto.Unmarshal(payload, m); err != nil {
			return nil, fmt.Errorf("gorums: unmarshaling %s: %w", kind, err)
		}
	}
	return m, nil
}
