# User Guide

Author: Hein Meling

You may wish to read the gRPC [Getting Started documentation](http://www.grpc.io/docs/) before continuing.
Gorums uses gRPC under the hood, and exposes some of its configuration.
Gorums also uses [Protocol Buffers](https://developers.google.com/protocol-buffers) to specify messages and RPC methods.

## Prerequisites

This guide describes how to use Gorums as a user.
The guide requires a working Go installation.
At least Go version 1.26 is required.

There are a few tools that need to be installed first:

1. Install version 3 of `protoc`, the Protocol Buffers Compiler.
   Installation of this tool is OS/distribution specific.

   On Linux/macOS/WSL with Homebrew you can use:

   ```shell
   brew install protobuf
   ```

   See the [releases](https://github.com/google/protobuf/releases) page for details and other releases.

2. Install the [Go code generator](https://github.com/protocolbuffers/protobuf-go) for `protoc`.
   It can be installed with the following command:

   ```shell
   go install google.golang.org/protobuf/cmd/protoc-gen-go@latest
   ```

3. Install the Gorums plugin:

   ```shell
   go install github.com/relab/gorums/cmd/protoc-gen-gorums@latest
   ```

## Creating and Compiling a Protobuf Service Description into Gorums Code

In this example we will create a simple storage service.
The storage can store a single `{value, timestamp}` tuple with methods for reading and writing state.

First, we define our storage as a gRPC service by using the protocol buffers interface definition language (IDL).
Refer to the protocol buffers [language guide](https://developers.google.com/protocol-buffers/docs/proto3) to learn more about the Protobuf IDL.

The runnable version of this example lives in `examples/storage`.
The protobuf definition for that example lives in `examples/storage/proto/storage.proto`.
If you are starting from scratch, you can still create your own module and use the same proto structure.

```shell
mkdir $HOME/storageexample
cd $HOME/storageexample
go mod init storageexample
go get github.com/relab/gorums
```

### Call Types

Gorums offers several call types including quorum calls, and one-way unicast and multicast communication.
To select a call type for a Protobuf service method, specify one of the following options (they cannot be combined):

| Call type               | Gorums option                  | Description                                                                                                                                     |
| ----------------------- | ------------------------------ | ----------------------------------------------------------------------------------------------------------------------------------------------- |
| Ordered RPC             | no option                      | FIFO-ordered synchronous RPC to a single node.                                                                                                  |
| Unicast                 | `gorums.unicast`               | FIFO-ordered one-way asynchronous unicast.                                                                                                      |
| Multicast               | `gorums.multicast`             | FIFO-ordered one-way asynchronous multicast.                                                                                                    |
| Quorum Call             | `gorums.quorumcall`            | FIFO-ordered asynchronous quorum call on a configuration of nodes.                                                                              |
| Synchronous Quorum Call | `gorums.quorumcall`            | Synchronous variant; chain a terminal method (`.First()`, `.Majority()`, `.All()`, `.Threshold(n)`) to block until the quorum threshold is met. |
| Correctable             | `gorums.quorumcall` + `stream` | Streaming quorum call; use `.Correctable(n)` to observe progressive updates as nodes respond.                                                   |

The `gorums.scatter` option combines with `gorums.quorumcall` or `gorums.multicast`.
It adds a client method that sends a different request to each node; see [Scatter: One Request per Node](#scatter-one-request-per-node).

A unicast or multicast method must declare `google.protobuf.Empty` as its response type, since the call has no reply.
The request may be any message, including `google.protobuf.Empty`.
`protoc-gen-gorums` rejects any other response type and names the method and the type in its error.

The generated API is similar to unary gRPC, unless the `stream` keyword is used in the proto definition.
A method without a Gorums option becomes a remote call, which replaces gRPC's unary RPC.
You do not need to generate a separate `_grpc.pb.go` file with `protoc-gen-go-grpc` for it.
Server streaming is only supported for quorum calls.
Client streaming is not supported.

```mermaid
sequenceDiagram
    participant Client
    participant Node A
    participant Node B

    Note over Client,Node B: Multicast (One-way)
    Client->>Node A: WriteMulticast(Req)
    Client->>Node B: WriteMulticast(Req)
    Note over Client: Client continues immediately

    Note over Client,Node B: Quorum Call (Synchronous)
    Client->>Node A: ReadQC(Req)
    Client->>Node B: ReadQC(Req)
    Node A-->>Client: ReadResponse(Value, Time)
    Node B-->>Client: ReadResponse(Value, Time)
    Note over Client: Client aggregates responses

    Note over Client,Node B: Correctable (Streaming)
    Client->>Node A: ReadCorrectable(Req)
    Client->>Node B: ReadCorrectable(Req)
    Node A-->>Client: ReadResponse(v1, t1)
    Node B-->>Client: ReadResponse(v1, t1)
    Note over Client: Client reads first quorum result
    Node A-->>Client: ReadResponse(v2, t2)
    Node B-->>Client: ReadResponse(v2, t2)
    Note over Client: Client reads updated quorum result
```

### Configuring Call Types in Protobuf

The following is a partial representation of `examples/storage/proto/storage.proto`, showing one RPC per call type.
The full service definition includes additional RPCs (e.g., `WriteRPC`, `WriteQC`) for completeness, but the examples here focus on one representative per call type.

```proto
edition = "2024";

package proto;
option go_package = "github.com/relab/gorums/examples/storage/proto";
option features.field_presence = IMPLICIT;
option features.enforce_naming_style = STYLE_LEGACY;

import "google/protobuf/empty.proto";
import "google/protobuf/timestamp.proto";
import "gorums.proto";

// Storage service defines the RPCs for a simple key-value storage system.
service Storage {
  // ReadRPC is a FIFO-ordered RPC to a single node.
  rpc ReadRPC(ReadRequest) returns (ReadResponse) {}

  // WriteUnicast is an asynchronous unicast to a single node.
  // No reply is collected.
  rpc WriteUnicast(WriteRequest) returns (google.protobuf.Empty) {
    option (gorums.unicast) = true;
  }

  // WriteMulticast is an asynchronous multicast to all nodes in a configuration.
  // No replies are collected.
  rpc WriteMulticast(WriteRequest) returns (google.protobuf.Empty) {
    option (gorums.multicast) = true;
  }

  // ReadQC is a FIFO-ordered synchronous quorum call.
  // Use terminal methods (.Majority(), .First(), etc.) to retrieve results.
  // Use .Async() to send at once and collect later, .Correctable(n) for progressive results.
  rpc ReadQC(ReadRequest) returns (ReadResponse) {
    option (gorums.quorumcall) = true;
  }

  // ReadCorrectable is a FIFO-ordered synchronous quorum call with server streaming.
  // The stream keyword enables correctable calls where nodes can send multiple
  // progressive updates. Use .Correctable(n) to watch for updates as they arrive.
  rpc ReadCorrectable(ReadRequest) returns (stream ReadResponse) {
    option (gorums.quorumcall) = true;
  }
}

// ReadRequest is the request message for Read RPCs and Read quorum calls.
message ReadRequest {
  string key = 1;
}

// ReadResponse is the response message for Read RPCs and Read quorum calls.
message ReadResponse {
  bool                      found = 1;
  string                    value = 2;
  google.protobuf.Timestamp time  = 3;
}

// WriteRequest is the request message for Write unicast and multicast calls.
message WriteRequest {
  string                    key   = 1;
  string                    value = 2;
  google.protobuf.Timestamp time  = 3;
}
```

For the `unicast` and `multicast` call types, the response message type will be unused by Gorums.

> **Generated names:** Gorums reserves the names `Config`, `Correctable`, `ID`, and `Node`.
> A message field named `ID` is fine; only type names are reserved.
> Gorums declares type aliases with these names in the generated `gorums.pb.go` file of each Go package.
> For a service `S`, Gorums also generates the client names `SClient`, `NewSClient`, and `sClient`, and the node client names `SNodeClient`, `NewSNodeClient`, and `sNodeClient`, but only for a client that the service has.
> It also generates the server names `SServer`, `UnimplementedSServer`, and `RegisterSServer`.
> Messages, enums, enum values, and oneof wrapper types in any `.proto` file of the same Go package cannot use these names.
> An RPC method may have any name, also `Config` or `Node`, because the clients have no helper methods.
> A method `M` with the `gorums.scatter` option also generates the client method `MScatter`, so no other method of the service may be named `MScatter`.
> The generator reports an error for a `.proto` file that uses one of these names.
> Do not name a `.proto` file `gorums.proto` in a directory with Gorums output, since its `gorums.pb.go` file would collide with the Gorums package file.
> The generator reports an error for such a file and asks you to rename it.

### Compiling the Service Definition

Next, we compile our service definition into Go code which includes:

1. Go code to access and manage the defined Protobuf messages.
2. A Gorums client API and server interface for the storage.

We simply invoke `protoc` to compile our Protobuf definition:

```shell
protoc -I="$(go list -m -f {{.Dir}} github.com/relab/gorums):." \
  --go_out=paths=source_relative:. \
  --gorums_out=paths=source_relative:. \
  storage.proto
```

The above step should produce three files named `storage.pb.go`, `storage_gorums.pb.go`, and `gorums.pb.go` in your package directory.
The first contains the Protobuf definitions of our messages.
The messages use the Opaque API, which is the default for edition 2024, so their fields are not exported.
Build a message with its builder type, for example `ReadRequest_builder{Key: "x"}.Build()`.
Read and write its fields with getters and setters, such as `GetKey` and `SetKey`.
The second contains the Gorums generated client and server interfaces.
The third declares the `Config`, `ID`, `Node`, and `Correctable` type aliases of the Go package.

### Examining the Gorums Generated Code

Let us examine the `storage_gorums.pb.go` file to see the code generated from our Protobuf definitions.
For the `Storage` service, Gorums generates two client interfaces.
`StorageClient` has the quorum calls and multicasts.
`StorageNodeClient` has the remote calls and unicasts.
The call type in the Protobuf definition decides which client a method belongs to.
A service with only one kind of call gets only that client.
Each client has a constructor:

```go
func NewStorageClient(config gorums.Config) StorageClient
func NewStorageNodeClient(node *gorums.Node) StorageNodeClient
```

The `StorageClient` methods target every node in the configuration.
A quorum call method returns a `*gorums.Call[*ReadRequest, *ReadResponse]` handle.
The handle embeds `*gorums.Responses[*ReadResponse]`, which provides the terminal methods.
The `Call` type also has an `Intercept` method, which registers client interceptors before the call is sent.
The one-way `WriteMulticast` method returns a `*gorums.OnewayCall[*WriteRequest]` handle, which also has an `Intercept` method.

A quorum call waits for replies when a terminal method is called.
Its `Async` method dispatches immediately and returns responses to collect later.
A one-way call dispatches when you call `Send` or `Async`.
Use the handle returned by `Async` to wait for dispatch to finish.

| Operation | Result |
| --- | --- |
| `client.WriteMulticast(ctx, req).Send()` | Errors up to and including queue admission |
| `h := client.WriteMulticast(ctx, req).Async()` | A handle for waiting on dispatch |
| `h.Wait()` | Any errors from queue admission or from writing queued calls to the local stream |

For a quorum call, `Async` returns a `*gorums.Responses`, which has all the terminal methods.
For a one-way call, it returns a `*gorums.OnewayAsync`.

When this guide says that a call *fails with* an error, the completion method returns that error.
For a quorum call, this is a terminal method.
For a one-way call, this is `Send` or `Wait`.

```go
type StorageClient interface {
	ReadQC(ctx context.Context, in *ReadRequest) *gorums.Call[*ReadRequest, *ReadResponse]
	ReadCorrectable(ctx context.Context, in *ReadRequest) *gorums.Call[*ReadRequest, *ReadResponse]
	WriteMulticast(ctx context.Context, in *WriteRequest) *gorums.OnewayCall[*WriteRequest]
	// ...
}
```

The `StorageNodeClient` methods target the client's node:

```go
type StorageNodeClient interface {
	ReadRPC(ctx context.Context, in *ReadRequest) (*ReadResponse, error)
	WriteUnicast(ctx context.Context, in *WriteRequest) *gorums.OnewayCall[*WriteRequest]
	// ...
}
```

```mermaid
flowchart LR
    cfg["gorums.Config"] -- "NewStorageClient(cfg)" --> client["StorageClient"]
    client -- "ReadQC(ctx, in)<br/>WriteMulticast(ctx, in)" --> all["every node in the configuration"]
    node["*gorums.Node"] -- "NewStorageNodeClient(node)" --> nodeClient["StorageNodeClient"]
    nodeClient -- "ReadRPC(ctx, in)<br/>WriteUnicast(ctx, in)" --> one["the client's node"]
```

Every call has the same shape: `client.Method(ctx, in)`.
The target is fixed when the client is built:

```go
client := pb.NewStorageClient(cfg)
resp, err := client.ReadQC(ctx, req).Majority()
err = client.WriteMulticast(ctx, req).Send()

leader := pb.NewStorageNodeClient(cfg.Node(leaderID))
resp, err = leader.ReadRPC(ctx, req)
err = leader.WriteUnicast(ctx, req).Send()
```

Follow these rules when you use the clients:

* **Build node clients where you need them.**
  A node client holds one pointer and owns nothing, so building one allocates nothing.
  Do not keep node clients in a struct or a map.
* **A nil node does not panic.**
  `cfg.Node(id)` returns nil if the configuration has no node with that ID.
  `NewStorageNodeClient(nil)` is legal.
  A remote call or unicast on that client fails with `gorums.ErrNoNode`.
  This error is a gRPC status error with the `InvalidArgument` code, because retrying cannot fix it.
* **Any node works.**
  The node can also be a node that is not in a configuration that you use for quorum calls.
* **An empty configuration does not panic.**
  A quorum call or multicast on an empty configuration sends nothing and fails with `gorums.ErrEmptyConfig`.
  This error is a gRPC status error with the `InvalidArgument` code.
  `Results()` yields one response whose `Err` is `gorums.ErrEmptyConfig`, and `Correctable` completes at once with this error.
* **Build a new client for a new configuration.**
  The configuration operations stay on `gorums.Config`.
  To call a different set of nodes, derive a new configuration and build a client for it.
  After a reconfiguration, build a new `StorageClient`, and build node clients from its nodes.

```go
smaller := cfg.Remove(nodeID)
smallerClient := pb.NewStorageClient(smaller)
```

A client does not own its configuration or its node.
It has no `Close` method; the close function from `NewConfig` closes the connections (see [Closing Configurations](#closing-configurations)).

Code that uses a client can take the interface as a parameter, so a test can replace it.
A test double must build the `*gorums.Call` and `*gorums.OnewayCall` values that the calls return.
The in-memory servers in `gorumstest` remain the main way to test.
When you add an RPC to the service, the interface gets a new method, and a hand-written double must add it too.

And this is our server interface:

```go
type StorageServer interface {
	ReadRPC(ctx gorums.ServerContext, request *ReadRequest) (response *ReadResponse, err error)
	WriteUnicast(ctx gorums.ServerContext, request *WriteRequest)
	WriteMulticast(ctx gorums.ServerContext, request *WriteRequest)
	ReadQC(ctx gorums.ServerContext, request *ReadRequest) (response *ReadResponse, err error)
	ReadCorrectable(ctx gorums.ServerContext, request *ReadRequest, send func(response *ReadResponse))
}
```

Unicast and multicast server methods return no response or error.
On the client side, `Send` reports errors up to and including queue admission.
The handle returned by `Async` lets you use `Wait` to also check for errors from writing queued calls to the local stream.

**Note:**
You may decide to keep the `.proto` file and the generated `.pb.go` files in a separate directory/package and import that package (the generated Gorums API) into your application.
We skip that here for the sake of simplicity.

## Implementing the StorageServer

We now describe how to implement the `StorageServer` interface from above.

```go
type storageSrv struct {
  mut   sync.Mutex
  state *ReadResponse
}

func (srv *storageSrv) ReadRPC(_ gorums.ServerContext, req *ReadRequest) (resp *ReadResponse, err error) {
  srv.mut.Lock()
  defer srv.mut.Unlock()
  return srv.state, nil
}

func (srv *storageSrv) WriteUnicast(_ gorums.ServerContext, req *WriteRequest) {
  srv.mut.Lock()
  defer srv.mut.Unlock()
  if req.GetTime().AsTime().After(srv.state.GetTime().AsTime()) {
    srv.state = ReadResponse_builder{Found: true, Value: req.GetValue(), Time: req.GetTime()}.Build()
  }
}

func (srv *storageSrv) WriteMulticast(_ gorums.ServerContext, req *WriteRequest) {
  srv.mut.Lock()
  defer srv.mut.Unlock()
  if req.GetTime().AsTime().After(srv.state.GetTime().AsTime()) {
    srv.state = ReadResponse_builder{Found: true, Value: req.GetValue(), Time: req.GetTime()}.Build()
  }
}

func (srv *storageSrv) ReadQC(_ gorums.ServerContext, req *ReadRequest) (resp *ReadResponse, err error) {
  srv.mut.Lock()
  defer srv.mut.Unlock()
  return srv.state, nil
}

func (srv *storageSrv) ReadCorrectable(_ gorums.ServerContext, req *ReadRequest, send func(response *ReadResponse)) {
  srv.mut.Lock()
  defer srv.mut.Unlock()
  send(srv.state)
}
```

There are some important things to note about implementing the server interfaces:

* The handlers run in the order messages are received.
* Requests carried by one stream start in the order that the sender sent them, up to the point where the handler calls `ServerContext.Release`.
  A sender uses one stream to each server until Gorums replaces that stream; see [Ordering Across Streams](#ordering-across-streams).
  See the auxiliary documentation for more information about [message ordering](./ordering.md) in Gorums.
* Messages from different senders may be received in a different order at the different servers.
  To guarantee messages from different senders are executed in-order at the different servers, you must use a total ordering protocol.
* Errors should be returned using the [`status` package](https://pkg.go.dev/google.golang.org/grpc/status?tab=doc).
* A handler must not modify a response after the handler returns or sends the response.
  For example, `ReadRPC` returns `srv.state`, so `WriteUnicast` replaces `srv.state` with a new message.
* Handlers for requests from the same stream start one at a time, in arrival order.
  `ServerContext.Release` lets the next request start before the handler returns, and the handler releases automatically when it returns.
  After `ctx.Release()` has been called, the handler may run concurrently with the handlers for the next requests.
  See [Request Ordering and ServerContext.Release](#request-ordering-and-servercontextrelease).

  ```go
  func (srv *storageSrv) ReadRPC(ctx gorums.ServerContext, req *ReadRequest) (resp *ReadResponse, err error) {
    // any code running before this will be executed in-order
    ctx.Release()
    // after Release() has been called, a new request handler may be started,
    // and thus it is not guaranteed that the replies will be sent back the same order.
    srv.mut.Lock()
    defer srv.mut.Unlock()
    return srv.state, nil
  }
  ```

* The context passed to the handlers is derived from the gRPC stream context, extended with any per-request metadata carried in the incoming message.
  This context can be used to retrieve [metadata](https://github.com/grpc/grpc-go/blob/master/Documentation/grpc-metadata.md)
  and [peer](https://godoc.org/google.golang.org/grpc/peer) information from the client.

To start the server, we need to create a *listener* and a *GorumsServer*, and then register our server implementation:

```go
func ExampleStorageServer(port int) {
  lis, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
  if err != nil {
    log.Fatal(err)
  }
  gorumsSrv := gorums.NewServer()
  srv := storageSrv{state: &ReadResponse{}}
  RegisterStorageServer(gorumsSrv, &srv)
  gorumsSrv.Serve(lis)
}
```

`Serve(lis)` serves on a listener you create.
A server with peers can call `ListenAndServe` instead, which listens on the server's own address from `WithPeers`.

`Server.Addr` reports the bound address (useful when the listener's port is `0`).
`Server.Stop` stops the server immediately, closing the listener it owns and any outbound configuration.
`Server.Stop` is safe to call before serving starts.

### Embedding the Unimplemented Server Type

A new RPC in a service adds a method to the server interface.
Each implementation must then add the method before it compiles again.

Gorums also generates the type `UnimplementedSServer` for each service `S`, such as `UnimplementedStorageServer`.
An implementation that embeds the type by value implements the server interface, also after the service gains an RPC:

```go
type storageSrv struct {
  UnimplementedStorageServer // must be embedded by value

  mut   sync.Mutex
  state *ReadResponse
}
```

The implementation overrides the methods that it supports.
Each inherited method replies with an error of code `codes.Unimplemented`:

| Method type                        | What the caller sees                                                                   |
| ---------------------------------- | -------------------------------------------------------------------------------------- |
| Remote call and quorum call        | The error is the node's reply.                                                         |
| Server-streaming                   | The error is the node's reply, which `Results` yields at once. The call stays open.    |
| Multicast and unicast              | The send succeeds. The client counts the reply in `Node.UnmatchedErrors`.              |

Server interceptors and `Handler.Run` receive the same error.

Embedding is optional.
Implement the server interface without the embedded type to make the compiler check that each RPC has a method.

### Request Ordering and ServerContext.Release

`ServerContext.Release` divides a handler into an ordered part and a concurrent part:

```text
handler(req):
    ┌─ ordered part ───────┐   requests from one stream pass one at a time, in arrival order
    │ assign seq, enqueue, │
    │ dispatch a relay     │
    └──────────────────────┘
    ctx.Release()
    ┌─ concurrent part ────┐   overlaps the handlers of later requests
    │ wait for replies,    │
    │ slow work, I/O       │
    └──────────────────────┘
    return reply
```

Code before `Release` runs in FIFO order for the requests of one stream.
Code after `Release` runs concurrently with the handlers of later requests from the same stream, so it must protect shared state, for example with a mutex.
A mutex gives mutual exclusion, but not arrival order, so it cannot restore an order that `Release` gave up.
A handler that does not call `Release` releases when it returns; the whole handler is then ordered, and the next request waits until the handler returns.
It is safe to call `Release` more than once.

A nested call follows the same rule: dispatching a call is ordered work, and waiting belongs in the concurrent part.
To continue after queue admission, call `Send` before `Release` or before returning from the handler.
To wait for a relay's local stream writes to finish, dispatch it with `Async` before `Release` and call `Wait` afterward:

```go
func (s *storageServer) WriteMulticast(ctx gorums.ServerContext, req *pb.WriteRequest) {
    s.store(req)
    // s.next is the configuration of the next hops.
    relay := pb.NewStorageClient(s.next).WriteMulticast(ctx, req).Async()
    ctx.Release()
    if err := relay.Wait(); err != nil {
        // handle the error; a one-way call has no reply to carry it
    }
}
```

`OnewayCall.Send`, `OnewayCall.Async`, and `Call.Async` (see [Async and Correctable Variants](#async-and-correctable-variants)) attempt queue admission before they return.
So when a handler dispatches its nested call before `Release`, the nested calls leave in the order in which the requests reached the handler.
A call dispatched after `Release` may overtake the same call from the handler of the next request.
That is correct only when the nested calls of different requests may run in any order, as for the nested reads in [Nested Quorum Calls with ServerContext.PeerConfig](#nested-quorum-calls-with-servercontextpeerconfig).

`ServerContext.ReceivedAt` returns the time at which the server read the request from its stream.
The server takes the time before the request waits for earlier requests of the same stream.
So `time.Since(ctx.ReceivedAt())` at the start of a handler is the time that the request waited in the queue.
A protocol that compares the arrival time of a message with a deadline reads `ReceivedAt`, not `time.Now`, so that a slow handler does not make a correct peer look late.
A server interceptor reads the same value.
A request that a server sends to itself has the time at which the call queued it.
When the request queue of the stream is full, the server reads later requests only after room opens, so their time is the read time; `WithServerRecvQueue` sets the queue size.
A handler that waits for a reply before `Release` keeps the next request waiting.
If the sender fills the stream's dispatch queue in the meantime, the wait lasts until the context ends; see [Send Queue Capacity and Backpressure](#send-queue-capacity-and-backpressure).

### Ordering Across Streams

A node sends its requests to a server on one stream.
Gorums replaces the stream when it is lost, and when the server asks the node to stop using the connection (a GOAWAY).
A new stream is an ordering boundary:

* Requests carried by one stream start in the order that the sender sent them, up to `Release`.
* A request from an older stream may overlap with, or start after, a request from the stream that replaced it.
* Gorums sends each call at most once: a call sent on the older stream is not sent again on the new stream.
* A call that fails with `ErrStreamDown` may already have run.

```mermaid
sequenceDiagram
    participant C as Client
    participant S as Server
    C->>S: m1 on stream 1
    Note over C,S: stream 1 is lost
    Note over C: m1 fails with ErrStreamDown
    C->>S: m2 on stream 2
    Note over S: m2 starts
    Note over S: m1 may start after m2, or overlap with it
```

The sender learns the following about a call when its stream is lost:

| Call state when the stream is lost              | Result of the call                        | Handler                        |
| ----------------------------------------------- | ----------------------------------------- | ------------------------------ |
| Two-way or streaming call, sent, awaiting reply | Fails with `ErrStreamDown`                | May have run, or may still run |
| Any call that is still in the send queue        | No error; the call goes on the new stream | Runs on the new stream         |
| One-way call, already written to the stream     | No error; `Wait` has returned nil         | May run, or may be lost        |
| One-way call whose write fails                  | Fails with the write error                | Does not run                   |

Two more errors report a two-way call that may have run: `codes.ResourceExhausted` (see [Oversized Requests](#oversized-requests)), and `ErrNodeClosed` for a call that awaited its reply when its configuration was closed.
A stream that the server refuses runs no handler; see [Refused Streams](#refused-streams).

After a GOAWAY, no call fails.
The calls already sent on the older stream complete there, and later calls use the new stream.
If the same server process serves both streams, for example because it limits the age of its connections with gRPC's `keepalive.ServerParameters.MaxConnectionAge`, requests from the two streams may overlap or change order without any error.

Gorums reports no event when it replaces a stream, and it gives a handler no identity for the stream that carried its request.
The server learns of a lost stream at its own time, which can be later than the sender.
It then ends the contexts of that stream's handlers and discards the stream's requests that have not started.

An application that needs an order across streams must carry that order in its requests:

* Add a sequence number to each request, and let the handler reject a request whose number is below the highest number that it has run for that sender.
* Identify the sender in the request, unless the sender is a peer configured with `WithPeers`.
  `ServerContext.SenderID` is stable across streams only for such a peer; see [Finding the Sender of a Request](#finding-the-sender-of-a-request).
* A sender that needs to know whether a request ran must use a two-way call and treat `ErrStreamDown` as "unknown".

## Using the StorageClient

Next, we write client code to call RPCs on our servers.
The first thing we need to do is to create a `Config` using `gorums.NewConfig`.
`NewConfig` establishes connections to the given nodes and returns a configuration
ready for making RPC calls, and a function that closes those connections.

We can forward gRPC dial options to `NewConfig` if needed.
Below we use only a simple insecure connection option.

```go
package proto

import (
  "log"

  "github.com/relab/gorums"
  "google.golang.org/grpc"
  "google.golang.org/grpc/credentials/insecure"
)

func ExampleStorageClient() {
  addrs := []string{
    "127.0.0.1:8080",
    "127.0.0.1:8081",
    "127.0.0.1:8082",
  }
  // Create a configuration including all nodes
  allNodesConfig, closeFn, err := gorums.NewConfig(
    gorums.NodeList(addrs),
    gorums.WithGRPCDialOptions(
      grpc.WithTransportCredentials(insecure.NewCredentials()),
    ),
  )
  if err != nil {
    log.Fatalln("error creating read config:", err)
  }
  defer closeFn()
```

A configuration is a set of nodes on which RPC calls can be invoked.
`NodeList` assigns a unique identifier to each node, in sorted address order.

The `Config` type has several useful methods for combining and filtering configurations.
Inspect the package documentation or source code for details.
Configurations derived from `allNodesConfig` share its connection pool, and only `closeFn` closes it; see [Closing Configurations](#closing-configurations).

A unicast call executes on the node of a `StorageNodeClient`.
We can now invoke the WriteUnicast RPC on each node in the configuration:

```go
  req := WriteRequest_builder{
    Key:   "mykey",
    Value: "42",
    Time:  timestamppb.Now(),
  }.Build()

  // Invoke WriteUnicast RPC on all nodes in config
  ctx := context.Background()
  for _, node := range allNodesConfig.Nodes() {
    err := NewStorageNodeClient(node).WriteUnicast(ctx, req).Send()
    if err != nil {
      log.Fatalln("write rpc returned error:", err)
    }
  }
```

While Gorums allows us to call RPCs on individual nodes as we did above, Gorums also provides call types *multicast* and *quorum call* that allow us to invoke an RPC on all nodes in a configuration with a single invocation, as we show in the next section.

## Quorum Calls

Instead of invoking an RPC explicitly on all nodes in a configuration, Gorums allows users to invoke a *quorum call* that sends RPCs to all nodes in parallel and collects responses.

Specifying the `quorumcall` option for RPC methods:

```protobuf
rpc ReadQC(ReadRequest) returns (ReadResponse) {
  option (gorums.quorumcall) = true;
}
```

The generated `StorageClient` interface has a method for each quorum call method:

```go
ReadQC(ctx context.Context, in *ReadRequest) *gorums.Call[*ReadRequest, *ReadResponse]
```

This method returns a `*gorums.Call[*ReadRequest, *ReadResponse]` handle.
The handle embeds `*gorums.Responses[*ReadResponse]`.
Thus, the handle offers the same ways to aggregate and process responses.

The short examples in the rest of this guide use a context named `ctx` and a client named `client`, created with `client := NewStorageClient(config)`.

### Terminal Methods for Response Aggregation

The `*gorums.Responses[T]` type provides built-in *terminal methods* for common aggregation patterns:

| Method                     | Returns                                    | Returns When                           |
| -------------------------- | ------------------------------------------ | -------------------------------------- |
| `.First()`                 | The first successful response              | One node responds successfully         |
| `.Majority()`              | The first successful response              | ⌈(n+1)/2⌉ nodes respond successfully   |
| `.All()`                   | The first successful response              | All n nodes respond successfully       |
| `.Threshold(k)`            | The first successful response              | k nodes respond successfully           |
| `.Aggregate(fn)`           | The result of your function `fn`           | `fn` returns                           |
| `.Reduce(k, initial, add)` | The accumulator that `add` builds          | k nodes respond successfully           |
| `.Matching(k, key)`        | An agreement: agreed response and evidence | k nodes send responses with equal keys |

Each terminal method blocks until its condition is met or the context is canceled, then returns a single result and an error.
`First`, `Majority`, `All`, and `Threshold` count replies; they do not compare them.
Each returns one response, the first successful one to arrive.
For a read that must return the newest value, use `Aggregate` or `Reduce`.
`Threshold(k)` panics if `k` is not positive.

### Using Terminal Methods

```go
func ExampleTerminalMethods(config gorums.Config) {
  ctx := context.Background()
  client := NewStorageClient(config)
  req := ReadRequest_builder{Key: "x"}.Build()

  // Fast reads: return first successful response
  reply, err := client.ReadQC(ctx, req).First()

  // Crash fault tolerance: require simple majority
  reply, err = client.ReadQC(ctx, req).Majority()

  // Wait for all nodes (useful for debugging)
  reply, err = client.ReadQC(ctx, req).All()

  // Custom threshold (e.g., f+1 for crash tolerance)
  f := 1
  reply, err = client.ReadQC(ctx, req).Threshold(f + 1)
}
```

Terminal methods return `gorums.ErrEmptyConfig` if the configuration is empty.
They return `gorums.ErrIncomplete` when:

* The context is canceled before the threshold is met
* Not enough successful responses are received
* All nodes return errors

### Aggregate: Custom Aggregation Functions

`Aggregate(fn)` passes the response sequence to your function `fn` and returns its result.
The result type does not have to be the response type.
This lets you write the call from left to right, with the aggregation function last:

```go
resp, err := client.ReadQC(ctx, ReadRequest_builder{Key: "x"}.Build()).Aggregate(newestReply)

func newestReply(
  seq gorums.ResponseSeq[*ReadResponse],
) (*ReadResponse, error) {
  var newest *ReadResponse
  for response := range seq {
    if response.Err != nil {
      continue
    }
    if newest == nil || newer(response.Value, newest) {
      newest = response.Value
    }
  }
  if newest == nil {
    return nil, gorums.ErrIncomplete
  }
  return newest, nil
}
```

The call is dispatched when `fn` starts to range over the sequence.
Your function decides how to handle each node error and when to stop.
`Aggregate` returns the error from `fn` unchanged.
`Aggregate` panics if `fn` is nil.

Use `Aggregate` when the built-in terminals do not fit.
For example, use it for correctable streams, for many updates from one node, or for a completion rule that depends on your protocol.

### Reduce: Folding Responses into State

`Reduce(n, initial, add)` folds the successful responses from up to `n` different nodes into an *accumulator*.
You choose the accumulator type.
It can be a counter, a selected response, a protocol struct, a map, or a certificate builder.

`Reduce` calls `add` once for each successful response:

* The first call gets `initial`.
  It may be nil, for example a nil map or pointer; `add` must then allocate the accumulator before it writes to it.
* Each later call gets the accumulator that the previous call returned.
* Each call gets a successful response with its `NodeID`, so the accumulator can record which nodes contributed.

`Reduce` does not pass responses with errors to `add`.
It also counts only the first successful response from each node; it ignores later responses from the same node.
`Reduce` stops after `n` successful responses and returns the accumulator.

This example collects Paxos promises from a majority of nodes.
The `PromiseQC` call and its message types are illustrative; they do not come from a proto file in this repository.

```go
// promises is the state that a proposer collects in the prepare phase.
type promises struct {
  from    []gorums.ID      // nodes that sent a promise
  highest *PromiseResponse // promise with the highest accepted round
}

func addPromise(
  acc promises,
  resp gorums.NodeResponse[*PromiseResponse],
) (promises, error) {
  if !resp.Value.GetOk() {
    return acc, fmt.Errorf("node %d: a higher round exists", resp.NodeID)
  }
  acc.from = append(acc.from, resp.NodeID)
  if acc.highest == nil || resp.Value.GetAcceptedRound() > acc.highest.GetAcceptedRound() {
    acc.highest = resp.Value
  }
  return acc, nil
}

quorum := config.Size()/2 + 1
acc, err := client.PromiseQC(ctx, PromiseRequest_builder{Round: round}.Build()).
  Reduce(quorum, promises{}, addPromise)
```

`Reduce` returns an error in these cases:

* If `add` returns an error, `Reduce` returns the accumulator from that call and the same error.
* If fewer than `n` nodes respond successfully, `Reduce` returns the latest accumulator and an error that matches `gorums.ErrIncomplete`.
  This error also holds node errors, except for skipped nodes.

In both cases, you can inspect the partial accumulator.
`Reduce` panics if `n` is not positive or if `add` is nil.

### Matching: Waiting for Responses That Agree

`Matching(n, key)` waits until `n` different nodes send responses that agree.
You give a `key` function that maps a response to a comparable value, such as a string or a struct with comparable fields.
Two responses agree when their keys are equal.
The key must compare by value.
A pointer key, such as the response itself, compares by address, so two responses never agree.
A key of type `any` that holds a slice compiles, but `Matching` panics when it puts the response in a bucket.

`Matching` puts each successful response in a bucket for its key.
When a bucket gets `n` responses, `Matching` returns a `gorums.Agreement[T]` with two fields:

* `Value` is the first response in that bucket.
* `Responses` holds the `n` responses in that bucket, in arrival order, each with its `NodeID`.

`Matching` counts each node at most once.
Only the first successful response from a node counts.
It ignores later responses from the same node, whatever their key.
Responses with errors never go into a bucket.

This PBFT-style example collects a *prepared certificate*.
The caller needs `2f+1` prepare responses that agree on the request digest, where `f` is the number of faulty nodes that the system tolerates.
The `PrepareQC` call and its message types are illustrative; they do not come from a proto file in this repository.

```go
// digestKey returns the request digest as a comparable key.
// A []byte is not comparable, so digestKey converts it to a string.
func digestKey(resp *PrepareResponse) string {
  return string(resp.GetDigest())
}

quorum := 2*f + 1
agreement, err := client.PrepareQC(ctx, PrepareRequest_builder{View: view, Sequence: seq, Digest: digest}.Build()).
  Matching(quorum, digestKey)
if err != nil {
  return err
}
// agreement.Value is a prepare response with the agreed digest.
// agreement.Responses shows which nodes sent a matching response, so it
// serves as the prepared certificate.
```

When you need only the agreed value, use `agreement.Value` and ignore the evidence.

If no key gets `n` responses, `Matching` returns an empty agreement and a `gorums.ErrIncomplete` error.
This error also holds the node errors, but not the skipped nodes.
`Matching` panics if `n` is not positive or if `key` is nil.

### Async and Correctable Variants

**Async dispatch.** `Async()` sends the requests at once and returns the dispatched `*gorums.Responses[T]`.
Any terminal method then collects the replies later:

```go
responses := client.ReadQC(ctx, ReadRequest_builder{Key: "x"}.Build()).Async()
// Do other work...
reply, err := responses.Majority()
```

Every terminal method works after `Async`, including `Aggregate`, `Reduce`, and `Matching`.
A call that you dispatch with `Async` accepts no interceptors: register them with `Intercept` before you call `Async`.
`Async` panics if the call was already dispatched.

A call buffers one reply per node, and a streaming call buffers ten.
When a streaming call gets more replies than its buffer holds, the node's receive path waits until the caller reads them or the context ends.
So read the replies of a streaming call soon after `Async`, or use `Correctable`.

**Correctable variant** provides progressive updates as more responses arrive:

| Method            | Description                                      | Returns           |
| ----------------- | ------------------------------------------------ | ----------------- |
| `.Correctable(n)` | Progressive updates until n successful responses | `*Correctable[T]` |

```go
corr := client.ReadCorrectable(ctx, ReadRequest_builder{Key: "x"}.Build()).Correctable(3)
<-corr.Watch(1) // Wait for the first response
reply, level, err := corr.Get()
<-corr.Done() // Wait until the call completes
reply, level, err = corr.Get()
```

The level is the number of successful responses so far.
A node of a streaming call can send several responses.
The call completes when the level reaches `n`.
If the responses end before that, for example because the context ends, the call completes with a `gorums.ErrIncomplete` error.

`Get` does not wait: it returns the latest response, the current level, and the error.
`Watch(level)` returns a channel that is closed when the call reaches that level or completes, including when it completes with an error.
If the call has already completed, `Watch` returns a closed channel.
`Done` returns a channel that is closed when the call completes.

`Correctable(n)` panics if `n` is not positive.
It panics before it sends any request.

Type inference covers most uses, as above.
To declare a variable or field that holds a correctable result, use the generic alias `Correctable`, which Gorums declares in each Go package:

```go
var corr *pb.Correctable[*pb.ReadResponse]
```

### Send-Timing Model

Understanding when messages are actually sent matters for ordering and for reasoning about concurrent calls.

**Quorum calls are lazy.** A quorum call is not dispatched until the caller calls a terminal method (`First`, `Majority`, `All`, `Threshold`, `Aggregate`, `Reduce`, `Matching`), `Async`, or `Correctable`, or ranges over `.Results()`.
So interceptors attached with `Intercept` can transform the requests before any message is sent.

**Async dispatches immediately.** `Async()` starts dispatch before it returns.
This preserves message ordering when one goroutine issues several calls in sequence:

```go
// Both calls are dispatched in order before either reply is read.
a := client.WriteQC(ctx, reqA).Async()
b := client.WriteQC(ctx, reqB).Async()
_, _ = a.Majority()
_, _ = b.Majority()
```

Collecting the replies one call after the other takes about as long as the slowest call, because the replies of both calls arrive in their buffers at the same time.

**Multicast and unicast dispatch on Send or Async.** Call `Send` or `Async` to dispatch a one-way call to each destination.
A destination whose send queue is full rejects the call with `ErrSendQueueFull`, and Gorums continues with the remaining destinations.
A multicast returns a per-node error for each rejection.
At each destination, handlers start in send order for requests on the same stream.
See [Ordering Across Streams](#ordering-across-streams).

`Send` reports errors up to and including queue admission.
Queued calls may still be waiting to be dispatched when `Send` returns.
`Async` returns a handle whose `Wait` method reports any errors from queue admission or from writing queued calls to the local stream.
Dispatch ends at the local transport.
One-way calls have no application reply.
For stream-health diagnostics, use `Node.LastErr` on the destination node.
Keep the handle from `Async` if you need its errors.

Choose how to send the request:

| Application need | Operation |
| --- | --- |
| Continue without waiting for dispatch | `Send()` |
| Wait for dispatch | `Async()`, then `Wait()` |
| Cancel queued requests | `Async()` |

`Send` fits protocol event loops, ordered one-way relays, and periodic state dissemination.
For example, a consensus core can record rejected destinations and release its state lock while Gorums transmits the accepted requests.
The application uses later protocol replies, timeouts, or periodic updates to recover missed messages.

Use `Async` followed by `Wait` when the next operation depends on dispatch finishing, or to pace the number of outstanding writes.
`Async` also lets context cancellation withdraw queued requests, whether the caller keeps or discards the handle.

Gorums serializes requests on the caller's goroutine, and `Intercept` calls application-supplied `MapRequest` functions on that goroutine too.
When sending while holding a protocol lock, large messages and slow `MapRequest` functions extend the time that the application holds the lock.

The server can reply with an error if it has no handler for the method or cannot decode the request.
For a one-way call, the client records these replies in `Node.UnmatchedErrors` on the destination node.
To see them while debugging, set a logger with `gorums.WithDialLogger`.
The configuration then logs each reply with the node ID, the method, the message ID, and the error:

```go
cfg, closeFn, err := gorums.NewConfig(nodes,
	gorums.WithDialLogger(log.New(os.Stderr, "gorums: ", log.LstdFlags)),
)
```

The count also includes an error reply to a two-way call that ended before its reply arrived.
A count of zero does not show that the server received a message or ran its handler; one-way calls have no acknowledgements.

`Send` checks the context before dispatch.
If the context has already ended, `Send` returns its error and sends nothing.
A call without a target fails with `ErrNoNode` or `ErrEmptyConfig` even then, as for every call type.
A request that `Send` accepted stays queued when the context ends later, so a deferred `cancel()` is safe:

```go
ctx, cancel := context.WithTimeout(parent, time.Second)
defer cancel()
return client.WriteMulticast(ctx, req).Send()
```

For `Async`, the context bounds the call until its stream writes complete.
If the context has already ended, the call sends nothing, and `Wait` returns the context error.
When the context ends, Gorums discards calls still in a send queue.
Some calls may still reach their handlers after cancellation.
Use `Async` to withdraw queued requests, for example with a context that ends with a protocol round.
A self-call that `Async` dispatched passes this context to its handler, so the context can end before the handler runs.

`Wait` can block on a stalled destination until the context ends.
Do not call it while holding a lock needed for protocol progress.
When the context ends during the wait, `Wait` returns the context error for a pending unicast.
For a multicast, the `QuorumCallError` holds the errors known so far and the context error for each destination whose dispatch is still pending.
So `errors.Is(err, context.DeadlineExceeded)` is true after a timeout, and `NodeErrors` shows which nodes rejected the request and which nodes stalled:

```go
err := client.WriteMulticast(ctx, req).Async().Wait()
if qcErr, ok := errors.AsType[gorums.QuorumCallError](err); ok {
    for id, nodeErr := range qcErr.NodeErrors() {
        log.Printf("node %d: %v", id, nodeErr)
    }
}
```

To keep only one outstanding stream write per destination, use `Async().Wait()`.
As with a quorum call, `Async` lets one goroutine keep several calls in flight:

```go
handles := make([]*gorums.OnewayAsync, 0, len(batch))
for _, req := range batch {
    handles = append(handles, client.WriteMulticast(ctx, req).Async())
}
for _, h := range handles {
    if err := h.Wait(); err != nil {
        log.Println("multicast failed:", err)
    }
}
```

To preserve relay order, a server handler must call `Send` or `Async` before `ServerContext.Release()`.
To wait for local stream writes to finish, it uses `Async` and calls `Wait` after `Release`, allowing the next request to start while it waits.
For details, see [Request Ordering and ServerContext.Release](#request-ordering-and-servercontextrelease).

Summary:

| Call type             | When Gorums starts dispatch                              |
| --------------------- | -------------------------------------------------------- |
| Quorum call           | On a terminal method, `Correctable`, or `Results` (lazy) |
| Quorum call, `Async`  | Before `Async` returns                                   |
| One-way call          | On `Send` (lazy)                                         |
| One-way call, `Async` | Before `Async` returns                                   |

**A cancelled call leaves the node's stream intact.**
When a call's context ends, the call returns, but the request may still be sent if it was already queued or in flight, and a late reply is discarded.
A node that stops reading its stream while its connection stays open stalls the sends behind it; calls to that node then fail fast with `ErrSendQueueFull` once its queue fills, so quorum calls proceed with the remaining nodes.
While a send to a node has been blocked for a second or longer, `Node.LastErr` reports `gorums.ErrSendStalled`, so `ByLastError` orders the node last.
gRPC keepalive, enabled with `gorums.WithGRPCDialOptions(grpc.WithKeepaliveParams(...))`, detects a node whose connection or process is gone; it does not detect a live node that has stopped reading one stream, since the transport still answers keepalive pings.

## Iterator-Based Custom Aggregation

For aggregation logic beyond the built-in terminal methods, write a function that ranges over the response sequence, and pass it to `.Aggregate(fn)`.
The function takes a `gorums.ResponseSeq[Resp]` and may return any type `Out`.
Its type is `gorums.AggregateFunc[Resp, Out]`, which also serves as the return type of a function that builds one.
The sequence yields each node's response as it arrives, so the function can decide when it has enough.
Each item holds three fields:

* `Value` is the response message; it is the zero value when `Err` is set.
* `Err` is the error from that node, or nil.
* `NodeID` identifies the node.

If the function stops after a fixed number of successful responses, `Reduce` is often simpler; see [Reduce](#reduce-folding-responses-into-state).

### Basic Iterator Pattern

```go
// newestValue returns the response with the most recent timestamp.
func newestValue(seq gorums.ResponseSeq[*ReadResponse]) (*ReadResponse, error) {
  var newest *ReadResponse
  for resp := range seq {
    if resp.Err != nil {
      continue // skip failed responses
    }
    if newest == nil || resp.Value.GetTime().AsTime().After(newest.GetTime().AsTime()) {
      newest = resp.Value
    }
  }
  if newest == nil {
    return nil, gorums.ErrIncomplete
  }
  return newest, nil
}

reply, err := client.ReadQC(ctx, ReadRequest_builder{Key: "x"}.Build()).Aggregate(newestValue)

// The same function works after Async.
reply, err = client.ReadQC(ctx, ReadRequest_builder{Key: "x"}.Build()).Async().Aggregate(newestValue)
```

`Aggregate` comes after `Intercept` in the chain, so the function sees the responses that the interceptors produce.

### Skipping Failed Responses

`IgnoreErrors()` returns a sequence that holds only the successful responses:

```go
func countSuccessful(seq gorums.ResponseSeq[*Response]) (int, error) {
  count := 0
  for range seq.IgnoreErrors() {
    count++
  }
  return count, nil
}
```

To skip responses on other conditions, use an `if` statement in the loop:

```go
// countValid counts the successful responses that pass isValid.
func countValid(seq gorums.ResponseSeq[*Response]) (int, error) {
  count := 0
  for resp := range seq.IgnoreErrors() {
    if !isValid(resp.Value) {
      continue // skip invalid responses
    }
    count++
  }
  return count, nil
}
```

To drop or change responses before a built-in terminal method sees them, use an interceptor; see [Interceptors for Request/Response Transformation](#interceptors-for-requestresponse-transformation).

### Per-Node Error Inspection

Range over the sequence directly when you need the error from each node:

```go
func repliesAndErrors(seq gorums.ResponseSeq[*Response]) (map[gorums.ID]*Response, error) {
  var errs []error
  replies := make(map[gorums.ID]*Response)
  for resp := range seq {
    if resp.Err != nil {
      errs = append(errs, fmt.Errorf("node %d: %w", resp.NodeID, resp.Err))
      continue
    }
    replies[resp.NodeID] = resp.Value
  }
  return replies, errors.Join(errs...)
}
```

Each response also has a `Latency` field: the round-trip time of that response, measured from the write of the request on the stream.
It is set also when the response carries an error status, and it is zero when the error comes from the calling side, such as a stream that is down.
Use it to keep your own statistics per call:

```go
func slowest(seq gorums.ResponseSeq[*Response]) (gorums.ID, time.Duration) {
  var id gorums.ID
  var worst time.Duration
  for resp := range seq {
    if resp.Latency > worst {
      id, worst = resp.NodeID, resp.Latency
    }
  }
  return id, worst
}
```

### Early Termination

Return from the loop as soon as you have enough responses.
The call discards the replies that arrive later.

```go
func firstTwo(seq gorums.ResponseSeq[*Response]) (*Response, error) {
  count := 0
  for resp := range seq.IgnoreErrors() {
    count++
    if count == 2 {
      return resp.Value, nil
    }
  }
  return nil, gorums.ErrIncomplete
}
```

### Functions That Need the Configuration Size

The sequence does not know the size of the configuration.
When the function needs it, for example to compute a quorum, return the function from a constructor that takes the size:

```go
// validatedMajority returns the first valid response once a majority of
// the nodes have sent valid responses. Invalid responses do not count.
func validatedMajority(size int) gorums.AggregateFunc[*ReadResponse, *ReadResponse] {
  quorum := size/2 + 1
  return func(seq gorums.ResponseSeq[*ReadResponse]) (*ReadResponse, error) {
    var first *ReadResponse
    valid := 0
    for resp := range seq.IgnoreErrors() {
      if !isValid(resp.Value) {
        continue
      }
      if first == nil {
        first = resp.Value
      }
      valid++
      if valid >= quorum {
        return first, nil
      }
    }
    return nil, gorums.ErrIncomplete
  }
}

reply, err := client.ReadQC(ctx, &ReadRequest{}).Aggregate(validatedMajority(config.Size()))
```

### Custom Return Types

The function may return a type that differs from the response type, such as a summary, a slice, or a number.
The first two examples use the `Control` service of the `benchkit` module (`github.com/relab/gorums/benchkit`).
Its `Stop` quorum call returns a `*benchkit.Result` from each node.

```go
// collectMemoryStats returns the memory statistics of every node that replies.
func collectMemoryStats(seq gorums.ResponseSeq[*benchkit.Result]) ([]*benchkit.MemoryStat, error) {
  var stats []*benchkit.MemoryStat
  for resp := range seq.IgnoreErrors() {
    r := resp.Value
    stats = append(stats, benchkit.MemoryStat_builder{
      Allocs: r.GetAllocsPerOp() * r.GetTotalOps(),
      Memory: r.GetMemPerOp() * r.GetTotalOps(),
    }.Build())
  }
  if len(stats) == 0 {
    return nil, gorums.ErrIncomplete
  }
  return stats, nil
}

control := benchkit.NewControlClient(config)
memStats, err := control.Stop(ctx, &benchkit.StopRequest{}).Aggregate(collectMemoryStats)
```

```go
// meanThroughput returns the mean throughput of the nodes that reply.
func meanThroughput(seq gorums.ResponseSeq[*benchkit.Result]) (float64, error) {
  var sum float64
  n := 0
  for resp := range seq.IgnoreErrors() {
    sum += resp.Value.GetThroughput()
    n++
  }
  if n == 0 {
    return 0, gorums.ErrIncomplete
  }
  return sum / float64(n), nil
}
```

```go
// requireAllSuccess fails at the first node error.
func requireAllSuccess(seq gorums.ResponseSeq[*Response]) (*Response, error) {
  var first *Response
  for resp := range seq {
    if resp.Err != nil {
      return nil, resp.Err
    }
    if first == nil {
      first = resp.Value
    }
  }
  if first == nil {
    return nil, gorums.ErrIncomplete
  }
  return first, nil
}
```

## Several Services

A `.proto` file may declare several services.
Several `.proto` files of one Go package may each declare services, too.
For each service, Gorums generates its own client interfaces, server interface, and register function.
All services can share one `gorums.Config` and one `gorums.Server`:

```mermaid
flowchart LR
    subgraph clientSide["client side"]
        cfg["gorums.Config"] -- "NewStorageClient(cfg)" --> storageClient["StorageClient"]
        cfg -- "NewAdminClient(cfg)" --> adminClient["AdminClient"]
    end
    subgraph serverSide["server side"]
        srv["gorums.Server"]
        storageSrv["StorageServer"] -- "RegisterStorageServer" --> srv
        adminSrv["AdminServer"] -- "RegisterAdminServer" --> srv
    end
    storageClient -- "proto.Storage.ReadQC" --> srv
    adminClient -- "proto.Admin.StatusQC" --> srv
```

For example, add an `Admin` service next to the `Storage` service:

```proto
service Admin {
  rpc StatusQC(StatusRequest) returns (StatusResponse) {
    option (gorums.quorumcall) = true;
  }
}
```

Register every service on the same server:

```go
srv := gorums.NewServer()
pb.RegisterStorageServer(srv, &storageSrv{})
pb.RegisterAdminServer(srv, &adminSrv{})
```

Each register function takes a `gorums.ServiceRegistrar`, an interface with one method, `RegisterHandler`.
`*gorums.Server` implements this interface and serves the registered methods.
An application can also implement the interface to receive the handlers of a service.
See [Storing and Ordering Requests](#storing-and-ordering-requests).

Bind a client of each service to the same configuration:

```go
storageClient := pb.NewStorageClient(cfg)
adminClient := pb.NewAdminClient(cfg)
reply, err := storageClient.ReadQC(ctx, pb.ReadRequest_builder{Key: "x"}.Build()).Majority()
status, err := adminClient.StatusQC(ctx, &pb.StatusRequest{}).Majority()
```

The clients use the connections of `cfg`; they open no connections of their own.
A node client of each service reaches one node of `cfg`, for example `pb.NewStorageNodeClient(cfg.Nodes()[0]).ReadRPC(ctx, req)`.
Each server in the configuration must register every service that a client calls.

Two services may declare methods with the same name.
Gorums sends each call with the full method name `package.Service.Method`, for example `proto.Storage.ReadQC`.
Thus, a call reaches the handler of the service that declares the method.

Two services in a Go package must not generate the same name.
For example, service `NewS` generates the interface `NewSClient`, and service `S` generates the constructor `NewSClient`.
The generator reports such a collision with the names of both services.

Gorums declares the `Config`, `Correctable`, `ID`, and `Node` aliases in the `gorums.pb.go` file of each Go package.
Every `protoc` run that generates Gorums code for the package writes this file with the same content, so you can compile the `.proto` files of a package in one run or in several, in any order.
If you remove the last Gorums `.proto` file of a package, delete the package's `gorums.pb.go` file too; no run removes it.
A run checks the generated names across the files of the package that it compiles or imports.
Thus, a single run for all `.proto` files of a Go package checks all names.

A Go package may also hold plain gRPC services.
Compile their `.proto` files with `protoc-gen-go-grpc` and without `--gorums_out`.
Gorums treats a method without a Gorums option as a remote call, so a run with `--gorums_out` generates Gorums code for every service of the files that it compiles.
A Gorums `.proto` file may import a plain gRPC file of the same Go package.
The collision check covers the `SServer`, `UnimplementedSServer`, and `RegisterSServer` names of a plain gRPC service in an imported file.
It does not cover the client names `SClient` and `NewSClient` that `protoc-gen-go-grpc` generates; a collision with them shows when the package compiles.

## Scatter: One Request per Node

A scatter call sends a different request to each node of a configuration, in one call.
To get one, add the `gorums.scatter` option to a quorum call or a multicast:

```proto
rpc WriteShard(Shard) returns (google.protobuf.Empty) {
  option (gorums.multicast) = true;
  option (gorums.scatter) = true;
}
```

The configuration client then has two methods for the RPC:

```go
WriteShard(ctx context.Context, in *Shard) *gorums.OnewayCall[*Shard]          // sends in to every node
WriteShardScatter(ctx context.Context, in []*Shard) *gorums.OnewayCall[*Shard] // sends in[i] to cfg[i]
```

Both methods call the same RPC, so the server has one handler, `WriteShard`.
A protocol can use the scatter method where each node needs its own request, and the other method where all nodes need the same request.
For example, a client can send one erasure-coded fragment to each node:

```go
client := NewStorageClient(cfg)
shards := encode(value, cfg.Size()) // shards[i] is for cfg[i]
if err := client.WriteShardScatter(ctx, shards).Async().Wait(); err != nil {
    return err
}
```

A quorum call with the option works the same way and returns a `*gorums.Call`:

```go
resp, err := client.ReadShardScatter(ctx, reqs).Majority()
```

A scatter call follows these rules:

* `in[i]` goes to `cfg[i]`, where `cfg` is the client's configuration.
  Build `in` in the order of `cfg`, for example with `for i, node := range cfg`.
  The values of the node IDs do not matter.
* If `len(in)` differs from `cfg.Size()`, the call sends nothing and fails with `gorums.ErrScatterCount`.
  On an empty configuration, the call fails with `gorums.ErrEmptyConfig` instead.
* A nil `in[i]` skips `cfg[i]`, like a `MapRequest` function that returns nil.
  A multicast leaves the skipped node out of its error, and a quorum call counts it as neither a reply nor an error.
* `MapRequest` interceptors work on a scatter call.
  Each function receives the request of its own node, and no function runs for a nil `in[i]`.
* In an interceptor, `CallContext.Request()` returns nil for a scatter call.
  Use `MapRequest` to see the request of each node.
* Errors name the node they belong to, as for other calls.
  Each node must appear once in the configuration; `NewConfig` and the `Config` methods return such configurations.
* `Send`, `Async`, `Wait`, and the terminal methods behave as for other calls.

`protoc-gen-gorums` rejects the `gorums.scatter` option on a method that is not a quorum call or a multicast.

## Interceptors for Request/Response Transformation

Gorums provides interceptors to transform requests and responses on a per-node basis.
Register them with `Call.Intercept` (or `OnewayCall.Intercept`) before the call is dispatched; interceptors are applied in call-site order and can be chained.

### MapRequest Interceptor

Transform requests before sending to each node:

```go
client := NewStorageClient(config)
resp, err := client.WriteQC(ctx, req).
    Intercept(
        gorums.MapRequest[*WriteRequest, *WriteResponse](func(req *WriteRequest, node *gorums.Node) *WriteRequest {
            // Customize request for each node
            return WriteRequest_builder{
                Key:   req.GetKey(),
                Value: fmt.Sprintf("%s-node-%d", req.GetValue(), node.ID()),
                Time:  req.GetTime(),
            }.Build()
        }),
    ).
    Majority()
```

`Intercept` calls the function at once, for each node in configuration order.
If it returns nil for a node, the call skips that node, and later `MapRequest` functions run only for the remaining nodes.

Go cannot infer the response type from the function argument, so `MapRequest` needs explicit type arguments: `MapRequest[Req, Resp]`.
Likewise, `MapResponse` needs the request type: `MapResponse[Req]`.

### MapResponse Interceptor

Transform responses received from each node:

```go
resp, err := client.ReadQC(ctx, req).
    Intercept(
        gorums.MapResponse[*ReadRequest](func(resp *ReadResponse, node *gorums.Node) *ReadResponse {
            // Transform response, e.g., tag the value with the node ID
            return ReadResponse_builder{
                Found: resp.GetFound(),
                Value: fmt.Sprintf("%s@node-%d", resp.GetValue(), node.ID()),
                Time:  resp.GetTime(),
            }.Build()
        }),
    ).
    Majority()
```

### Multicast/Unicast with MapRequest

```go
// Send different messages to each node in a multicast
client := NewStorageClient(config)
client.WriteMulticast(ctx, &WriteRequest{}).
    Intercept(
        gorums.MapRequest[*WriteRequest, *emptypb.Empty](func(msg *WriteRequest, node *gorums.Node) *WriteRequest {
            return WriteRequest_builder{Value: fmt.Sprintf("node-%d", node.ID())}.Build()
        }),
    ).
    Send()
```

The response type of a one-way call is always `google.protobuf.Empty`, so their interceptors use `*emptypb.Empty` (from `google.golang.org/protobuf/types/known/emptypb`) as `Resp`.

To send one request per node, built ahead of the call, use a [scatter call](#scatter-one-request-per-node) instead.

### Custom Interceptors

Beyond the built-in `MapRequest` and `MapResponse` interceptors, you can create custom interceptors for logging, filtering, or other cross-cutting concerns.

A custom interceptor has the signature:

```go
func(ctx *gorums.CallContext[Req, Resp], next gorums.ResponseSeq[Resp]) gorums.ResponseSeq[Resp]
```

The interceptor receives:

* `ctx` - the `CallContext` providing access to:
  * `.Request()` - the original request
  * `.Config()` - the configuration being used
  * `.Method()` - the RPC method name
  * `.Nodes()` - all nodes in the configuration
  * `.Node(id)` - get a specific node by ID
  * `.Size()` - number of nodes in the configuration
* `next` - the response iterator from the previous interceptor (or the default iterator)

The interceptor returns a new `ResponseSeq` that wraps `next` with custom logic.

#### Chaining Interceptors

Multiple interceptors can be passed to `Intercept` and are executed in order:

```go
client := NewStorageClient(config)
resp, err := client.ReadQC(ctx, req).
    Intercept(
        loggingInterceptor,
        gorums.MapRequest[*ReadRequest, *ReadResponse](transformFunc),
        filterInterceptor,
    ).
    Majority()
```

#### Example: Logging Interceptor

Create a logging interceptor that wraps the response iterator:

```go
func LoggingInterceptor[Req, Resp proto.Message](
    ctx *gorums.CallContext[Req, Resp],
    next gorums.ResponseSeq[Resp],
) gorums.ResponseSeq[Resp] {
    startTime := time.Now()
    log.Printf("[%s] Starting quorum call with request: %v", ctx.Method(), ctx.Request())

    // Wrap the response iterator to log each response
    return func(yield func(gorums.NodeResponse[Resp]) bool) {
        count := 0
        for resp := range next {
            count++
            if resp.Err != nil {
                log.Printf("[%s] Node %d error: %v", ctx.Method(), resp.NodeID, resp.Err)
            } else {
                log.Printf("[%s] Node %d response received", ctx.Method(), resp.NodeID)
            }
            if !yield(resp) {
                log.Printf("[%s] Iteration stopped after %d responses", ctx.Method(), count)
                return
            }
        }
        log.Printf("[%s] Completed: %d responses in %v", ctx.Method(), count, time.Since(startTime))
    }
}

// Usage
resp, err := client.ReadQC(ctx, req).
    Intercept(LoggingInterceptor[*ReadRequest, *ReadResponse]).
    Majority()
```

#### Example: Response Filtering Interceptor

Filter out responses that don't meet certain criteria:

```go
func FilterInterceptor[Req, Resp proto.Message](
    shouldInclude func(Resp) bool,
) gorums.ClientInterceptor[Req, Resp] {
    return func(ctx *gorums.CallContext[Req, Resp], next gorums.ResponseSeq[Resp]) gorums.ResponseSeq[Resp] {
        return func(yield func(gorums.NodeResponse[Resp]) bool) {
            for resp := range next {
                // Skip responses that don't pass the filter
                if resp.Err == nil && !shouldInclude(resp.Value) {
                    continue
                }
                if !yield(resp) {
                    return
                }
            }
        }
    }
}

// Usage: only include responses with timestamp > threshold
threshold := time.Now().Add(-1 * time.Hour)
resp, err := client.ReadQC(ctx, req).
    Intercept(
        FilterInterceptor[*ReadRequest, *ReadResponse](func(r *ReadResponse) bool {
            return r.GetTime().AsTime().After(threshold)
        }),
    ).
    Majority()
```

#### Example: Counting Interceptor

Count responses passing through the interceptor:

```go
func CountingInterceptor[Req, Resp proto.Message](
    counter *int,
) gorums.ClientInterceptor[Req, Resp] {
    return func(_ *gorums.CallContext[Req, Resp], next gorums.ResponseSeq[Resp]) gorums.ResponseSeq[Resp] {
        return func(yield func(gorums.NodeResponse[Resp]) bool) {
            for resp := range next {
                *counter++
                if !yield(resp) {
                    return
                }
            }
        }
    }
}
```

**Note:** Custom interceptors can be defined in any package. The `CallContext` type and `ClientInterceptor` signature are exported from the gorums package.

### Server-Side Interceptors

Gorums also supports server-side interceptors that wrap inbound RPC handlers, similar to gRPC server interceptors.
A server-side interceptor implements the `gorums.ServerInterceptor` signature:

```go
type ServerInterceptor func(ctx gorums.ServerContext, in *gorums.Message, send func(proto.Message), next gorums.Handler) error
```

You can pass multiple interceptors when starting a Gorums server.
They can perform logging, latency injection, metadata insertion, and request validation before sending the request to the handler.

A handler sends each response through `send`, and returns an error if the call fails.
The same rule holds for every call type:

* Unary call: the handler calls `send` once.
* Streaming call: the handler calls `send` once for each response.
* One-way call: the handler never calls `send`.

To inspect or replace the responses, the interceptor gives `next` a new `send` function.
This function inspects or replaces each response, and then calls the original `send`.
A call either responds or fails.
If `next` returns an error before any response was sent, the server sends the error to the caller as the call's reply.
An error returned after a response was sent is a programming error.
The server discards it and logs it with the logger set by `gorums.WithServerLogger`, which defaults to the standard logger.
The servers that `gorumstest` starts use `gorumstest.ServerLogger`, which fails the test instead.
A streaming handler that must report a problem after its first response puts it in a response message.
An interceptor that does not need the responses passes its `send` argument to `next` unchanged.
It must not pass `nil`, because then the handler cannot send its responses.

Below are several examples based on the `examples/interceptors` package.

#### Server-Side Logging Interceptor

This interceptor logs each request, each response, and the handler's duration and error.
It works for every call type, because it sees the responses through `send`:

```go
func LoggingInterceptor(addr string) gorums.ServerInterceptor {
    return func(ctx gorums.ServerContext, in *gorums.Message, send func(proto.Message), next gorums.Handler) error {
        req := in.As[proto.Message]()
        log.Printf("[%s]: LoggingInterceptor(incoming): Method=%s, Message=%s", addr, in.GetMethod(), req)

        start := time.Now()
        err := next(ctx, in, func(resp proto.Message) {
            log.Printf("[%s]: LoggingInterceptor(outgoing): Method=%s, Message=%v", addr, in.GetMethod(), resp)
            send(resp)
        })
        log.Printf("[%s]: LoggingInterceptor(done): Method=%s, Duration=%s, Err=%v", addr, in.GetMethod(), time.Since(start), err)
        return err
    }
}
```

A unary handler calls `send` before it returns, so the reply leaves the server before the interceptor's code after `next` runs.
For the same reason, an interceptor cannot fail a call after `next` has sent a response: such an error is discarded and logged.
To reject a request, return the error before calling `next`.

#### Delay and Metadata Interceptors

An interceptor can delay a request, or add metadata to the handler's context:

```go
func DelayedInterceptor(ctx gorums.ServerContext, in *gorums.Message, send func(proto.Message), next gorums.Handler) error {
    delay := 50 * time.Millisecond
    time.Sleep(delay)
    return next(ctx, in, send)
}

func MetadataInterceptor(ctx gorums.ServerContext, in *gorums.Message, send func(proto.Message), next gorums.Handler) error {
    // Add a custom metadata field for the handler
    md, _ := metadata.FromIncomingContext(ctx)
    md = metadata.Join(md, metadata.Pairs("customKey", "customValue"))
    ctx.Context = metadata.NewIncomingContext(ctx.Context, md)
    return next(ctx, in, send)
}
```

`DelayedInterceptor` runs in the ordered part of the handler, so its sleep delays every later request on the same stream.
With delay `d`, `k` requests that arrive together start after `d`, `2d`, ..., `k·d`; a network link with latency `d` delivers them all after `d`.
The sleep does not model link latency.
Calling `ctx.Release()` before the sleep lets later requests start, but gives up their order.

#### Changing a Request

Handlers and interceptors must not modify a request.
This rule covers `in`, `in.Proto`, and the entries that `in.GetEntry()` returns.
A service method receives `in.Proto` as the request argument, so a service method must not modify the argument.

To change a request, an interceptor passes a modified copy to `next`.
The first interceptor below replaces the decoded message, and the second interceptor removes metadata entries:

```go
// NormalizeInterceptor replaces the decoded message, and shares the wire message.
func NormalizeInterceptor(ctx gorums.ServerContext, in *gorums.Message, send func(proto.Message), next gorums.Handler) error {
    out := &gorums.Message{Proto: normalize(in.Proto), Message: in.Message}
    return next(ctx, out, send)
}

// StripTokenInterceptor removes the metadata entries with the key "token".
func StripTokenInterceptor(ctx gorums.ServerContext, in *gorums.Message, send func(proto.Message), next gorums.Handler) error {
    out := &gorums.Message{Proto: in.Proto, Message: proto.CloneOf(in.Message)}
    out.SetEntry(slices.DeleteFunc(out.GetEntry(), func(entry *gorums.MetadataEntry) bool {
        return entry.GetKey() == "token"
    }))
    return next(ctx, out, send)
}
```

Clone the wire message before you change the entries.
The statement `out := *in` copies only the struct, so `out` and `in` still share one wire message.

A change to the entries has no effect on the metadata in the handler's context, because Gorums sets the context before the interceptors run.
To change the metadata in the context, replace `ctx.Context`, as `MetadataInterceptor` does.

#### Rejecting Requests (Filtering)

A server interceptor can also stop a request from reaching the handler entirely.
It returns an error without calling `next`, and the server sends the error to the caller.

```go
// NoFooAllowedInterceptor rejects requests for messages with key "foo".
func NoFooAllowedInterceptor[T interface{ GetKey() string }](ctx gorums.ServerContext, in *gorums.Message, send func(proto.Message), next gorums.Handler) error {
    if req, ok := in.As[proto.Message]().(T); ok {
        if req.GetKey() == "foo" {
            return fmt.Errorf("requests for key 'foo' are not allowed")
        }
    }
    return next(ctx, in, send)
}
```

## Storing and Ordering Requests

An application can store a request that a server received, and run the request later with the service's own handler.
The main use is a replicated state machine, where every replica runs the same requests in the same order.

Clients send requests concurrently, so the replicas must first agree on the order.
A protocol such as Multi-Paxos decides the order with nested calls between the replicas, before the server replies to the client.
In the diagram, the leader sends `Accept` to propose a position for the request, and `Commit` when a majority has accepted the position.
Then each replica runs the request:

```mermaid
sequenceDiagram
    participant C as Client
    participant A as Server A, the leader
    participant B as Servers B and C
    C->>A: Deposit request
    Note over A: interceptors, then replicate<br/>context: the client's call
    A->>B: Accept with the request bytes
    B-->>A: accepted
    A->>B: Commit
    Note over A,B: each replica calls execute, then Handler.Run<br/>context: the replica's own
    A-->>C: Deposit response
```

### Implementing a Registrar

The application implements `gorums.ServiceRegistrar` to receive the handlers of a service.
The `Replicator` in this example stores each service handler, and registers `replicate` on the server.
The server calls `replicate` for each request, and only `execute` runs the service handler:

```go
type Replicator struct {
    srv      *gorums.Server
    handlers map[string]gorums.Handler // the service handlers, by method
}

// RegisterHandler stores the service handler, and registers replicate on the server.
func (r *Replicator) RegisterHandler(method string, handler gorums.Handler) {
    r.handlers[method] = handler
    r.srv.RegisterHandler(method, r.replicate)
}

// replicate proposes the request and sends the result to the client.
func (r *Replicator) replicate(ctx gorums.ServerContext, in *gorums.Message, send func(proto.Message)) error {
    data, err := in.MarshalRequest()
    if err != nil {
        return err
    }
    resp, err := r.proposeAndWait(ctx, data)
    if err != nil {
        return err
    }
    send(resp)
    return nil
}

// execute runs a decided request. Every replica calls execute with a context of its own.
func (r *Replicator) execute(ctx context.Context, data []byte) (proto.Message, error) {
    req, err := gorums.UnmarshalRequest(data)
    if err != nil {
        return nil, err
    }
    handler, ok := r.handlers[req.GetMethod()]
    if !ok {
        return nil, fmt.Errorf("%s is not replicated", req.GetMethod())
    }
    return handler.Run(ctx, req)
}
```

The first argument of the register function selects how a service runs.
The server must serve the Paxos service directly, because its `Accept` and `Commit` methods decide the order:

```go
pb.RegisterBankServer(replicator, &bankSrv{}) // replicated
pb.RegisterPaxosServer(srv, &paxosSrv{})      // served directly
```

### Choosing Services to Replicate

Replicate a service only if every method sends exactly one response.
`Run` returns only the last response of a streaming method.
A one-way method sends no response, so `replicate` has nothing to send.

The handlers must give the same result on every replica.
Therefore, a handler must not use the local time or call other servers.

### Using Interceptors with a Registrar

The server's interceptors wrap `replicate`.
The interceptors run once for each call, before `replicate` proposes the request.
The interceptors do not run when a replica executes a decided request.

A client can send the same request to several servers, and each server runs the interceptors.
The replicas execute the request that the interceptors of the proposing server passed to `replicate`.
If an interceptor on another server rejects the request, only the call to the other server fails.

### Contents of a Stored Request

`MarshalRequest` stores the method, `Proto`, and the metadata entries of a request.

The metadata entries are the metadata that the client attached to the call, and can include credentials.
To remove credentials, install an interceptor such as `StripTokenInterceptor`; see [Changing a Request](#changing-a-request).

A stored request does not include these kinds of metadata:

* Metadata that an interceptor adds to the context.
* Metadata that a client sends once for the whole stream, with `gorums.WithMetadata`.

### Running a Stored Request

Each replica calls `Handler.Run` to run a decided request.
`Run` returns the response that the service handler sends on this replica, and the error that the handler returns.
The server that the client called sends its response to the client, and the other replicas ignore their responses.

The service handler can read the metadata of the request from its context, as in a call.
If the handler needs the identity of the client, put the identity in the request or in the request's metadata.

`replicate` and `execute` use different contexts:

| Function | Runs on | Context |
| --- | --- | --- |
| `replicate` | The server that the client called | The `ServerContext` of the client's call |
| `execute` | Every replica | A context that belongs to the replica |

`execute` cannot use the context of the client's call, because the call exists only on one server.
Each replica passes its own context to `Run`.

Therefore, `Handler.Run` gives the service handler a `ServerContext` that describes no call:

| Method | Result under `Run` |
| --- | --- |
| `SenderID` | 0 |
| `ReceivedAt` | The zero time |
| `Release` | No effect |
| `PeerConfig`, `ConnectedPeers`, `ConnectedClients` | nil; a quorum call or multicast on a nil configuration returns `gorums.ErrEmptyConfig` |

A client can send a request again to another server, e.g., if the first server did not reply.
Therefore, a consensus protocol can order the request twice.
It is the application's responsibility to detect duplicate requests.

To test a handler without a server, create a request with `gorumstest.Request`, and pass the request to `Run`.

## Server Configuration Callbacks

Two server options expose hooks that fire at connection or configuration change time.
Both are passed to `gorums.NewServer` as `ServerOption` values.

### WithConnectCallback

`WithConnectCallback` registers a function called each time a node opens or reopens a stream to this server.

**Signature:**

```go
gorums.WithConnectCallback(func(ctx context.Context) {})
```

**When it runs:** immediately after a new stream is accepted by the server, before any messages are processed on that stream.

**What is available:** the `context.Context` is the gRPC stream context.
`metadata.FromIncomingContext(ctx)` returns all key/value metadata pairs sent by the connecting client.
`peer.FromContext(ctx)` (from `google.golang.org/grpc/peer`) returns the remote network address.

**Safe side effects:** reading metadata, logging, writing to atomics, or signaling a channel.
The callback runs synchronously during stream setup — keep it fast and do not call back into the `*gorums.Server`.

#### Example: Logging Incoming Metadata

The following example shows how a server can extract a custom `client-id` metadata value sent by each connecting node.
This pattern is exercised in `server_test.go`.

```go
gorumsSrv := gorums.NewServer(
    gorums.WithConnectCallback(func(ctx context.Context) {
        md, ok := metadata.FromIncomingContext(ctx)
        if !ok {
            return
        }
        if vals := md.Get("client-id"); len(vals) > 0 {
            log.Printf("peer connected, client-id=%s", vals[0])
        }
    }),
)
```

The connecting client attaches the metadata with `WithMetadata`:

```go
config, closeFn, err := gorums.NewConfig(
    gorums.NodeList(addrs),
    gorums.WithMetadata(metadata.New(map[string]string{"client-id": "replica-3"})),
    gorums.WithGRPCDialOptions(grpc.WithTransportCredentials(insecure.NewCredentials())),
)
if err != nil {
    return err
}
defer closeFn()
```

For per-call metadata, attach values to the call's context with `metadata.AppendToOutgoingContext`.
Keys ending in `-bin` carry arbitrary bytes in Go strings, which the handler receives through `metadata.FromIncomingContext`.

### WithPeerChange

`WithPeerChange` registers a `func(gorums.Config)` callback for a server configured with `WithPeers`.
The server calls it once with the initial connected-peer configuration, then whenever a peer connection comes up or goes down.

**Signature:**

```go
gorums.WithPeerChange(func(cfg gorums.Config) { ... })
```

**When it runs:** the first call happens when `NewServer` installs the peer configuration.
Later calls report changes to peer connections.
The first call may already include connected peers.

**What is available:** a configuration of the connected peers, sorted by node ID.
The self-node (this server's own ID) is always included regardless of connectivity.

**Safe side effects:** signaling a channel, writing to an atomic, or copying the slice.
Every callback runs while the server holds the lock that guards its peer and client views, including the first callback.
It must **not** call `ConnectedPeers`, `ConnectedClients`, `WaitForPeers`, `WaitForClients`, or any other blocking method.
Do not perform blocking or long-running work inside the callback.

#### Example: Tracking Connected Peers

The following shows an example of how to track the number of connected peers with an atomic counter.
The first callback sets the count during `NewServer`.
Later callbacks update it as peers connect or disconnect.

```go
var connectedCount atomic.Int64

gorumsSrv := gorums.NewServer(
    gorums.WithPeers(myAddr, gorums.NodeList(peerAddrs),
        gorums.WithGRPCDialOptions(grpc.WithTransportCredentials(insecure.NewCredentials())),
    ),
    gorums.WithPeerChange(func(cfg gorums.Config) {
        connectedCount.Store(int64(cfg.Size()))
    }),
)
defer gorumsSrv.Stop()

log.Printf("%d peers connected", connectedCount.Load())
```

## Waiting for Configuration

Once the server is serving, use `Server.WaitForPeers` to wait for peers or `Server.WaitForClients` to wait for back-channel clients.
They block until a condition on the configuration is satisfied, or until the context is cancelled or the system is stopped.

```go
// Wait until all three peers are connected.
ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
defer cancel()
if err := srv.WaitForPeers(ctx, func(cfg gorums.Config) bool {
    return cfg.Size() == 3
}); err != nil {
    log.Fatal("peers did not connect in time:", err)
}
```

To wait until every peer in `PeerConfig()` is connected, pass `srv.AllPeersConnected` as the condition.

The condition is checked immediately against the current configuration, so the call returns without blocking if the condition is already satisfied.

### WaitForPeers

`WaitForPeers` waits on the connected-peer configuration — the subset of `PeerConfig()` that is currently reachable, plus the local node itself (see `ConnectedPeers()`).
Use this when work must wait for a quorum of static cluster members.

```go
err := srv.WaitForPeers(ctx, func(cfg gorums.Config) bool {
    return cfg.Size() >= quorumSize
})
```

### WaitForClients

`WaitForClients` waits on the client-peer configuration — the set of anonymous clients that have connected dynamically and are reachable for back-channel calls.
Use this when a server should not proceed until a minimum number of clients have registered.

```go
err := srv.WaitForClients(ctx, func(cfg gorums.Config) bool {
    return cfg.Size() >= expectedClients
})
```

### Return values

| Condition                         | Return value        |
| --------------------------------- | ------------------- |
| `cond` returns `true`             | `nil`               |
| `ctx` is cancelled or times out   | `ctx.Err()`         |
| `srv.Stop()` called before `cond` | `gorums.ErrStopped` |

### Relationship to `WithPeerChange`

`WaitForPeers` and `WithPeerChange` serve complementary purposes.
`WithPeerChange` reports the initial connected-peer state and later changes, for example to update an atomic counter or signal another goroutine.
`WaitForPeers` is suited for startup synchronization — blocking until the cluster reaches a desired state before the application begins normal operation.
Unlike `WithPeerChange`, `WaitForPeers` composes naturally with `context.WithTimeout` and `context.WithCancel`.

## Error Handling

Gorums provides structured error types to help you understand and handle failures in quorum calls.
The primary error type is `QuorumCallError`, which contains detailed information about which nodes failed and why.

### QuorumCallError

A `QuorumCallError` is returned when a quorum call fails.
It provides the following methods:

* **`Cause() error`** - Returns the underlying cause of the failure (e.g., `ErrIncomplete`, `ErrSendFailure`)
* **`NumErrors() int`** - Returns the number of nodes that failed
* **`NodeErrors() iter.Seq2[uint32, error]`** - Iterates over the IDs of the failed nodes and their errors
* **`Unwrap() []error`** - Supports error unwrapping for use with `errors.Is` and `errors.As`

The error implements Go's standard error unwrapping interface, allowing `errors.Is` and `errors.AsType` to check both the direct cause and any wrapped node-specific errors.

#### Common Error Causes

Gorums defines several sentinel errors that commonly appear as the cause of a `QuorumCallError`:

* **`ErrIncomplete`** - The call could not be completed due to insufficient non-error replies to form a quorum
* **`ErrSendFailure`** - Message sending failed for one or more nodes

### Error Handling Example

Here's how to properly handle errors from a quorum call:

```go
func handleQuorumCall(client StorageClient, req *ReadRequest) {
  ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
  defer cancel()

  reply, err := client.ReadQC(ctx, req).Majority()

  if err != nil {
    // Check if it's a QuorumCallError
    if qcErr, ok := errors.AsType[gorums.QuorumCallError](err); ok {
      log.Printf("Quorum call failed: %v", qcErr.Cause())
      log.Printf("Failed nodes: %d", qcErr.NumErrors())

      // Handle specific cause types
      if errors.Is(err, gorums.ErrIncomplete) {
        // Not enough replies to form a quorum
        log.Println("Insufficient responses to reach quorum")
      }
    }

    // Check the context to find out if the call timed out or was canceled
    if errors.Is(ctx.Err(), context.DeadlineExceeded) {
      log.Println("Quorum call timed out")
    } else if errors.Is(ctx.Err(), context.Canceled) {
      log.Println("Quorum call was canceled")
    }
    return
  }

  // Process successful reply
  log.Printf("Read successful: %v", reply)
}
```

When the context ends before the threshold is met, the call fails with a `QuorumCallError` whose cause is `gorums.ErrIncomplete`.
The call stops collecting replies at once, so the error does not hold an error for each node that did not reply in time.
Thus, `errors.Is(err, context.DeadlineExceeded)` is usually false after a timeout.
Check `ctx.Err()` instead, as the example does.

### Checking for Specific Error Types

Use `errors.Is` and `errors.AsType` to check for specific error types, including both the direct cause and any node-specific errors:

```go
// Check if the error is caused by insufficient responses
if errors.Is(err, gorums.ErrIncomplete) {
  // Handle incomplete quorum
}

// Check if any node returned a specific gRPC status code
if qcErr, ok := errors.AsType[gorums.QuorumCallError](err); ok {
  for _, nodeErr := range qcErr.Unwrap() {
    if status.Code(nodeErr) == codes.Unavailable {
      // Handle an unavailable node
    }
  }
}

// Extract custom error types from node failures
if customErr, ok := errors.AsType[MyCustomError](err); ok {
  // Handle custom error from a node
}
```

Do not match a status code with `errors.Is(err, status.Error(codes.Unavailable, ""))`.
A gRPC status error matches another status error only if the code, the message, and the details are all equal.
Use `status.Code` on each node error instead.
`errors.Is` works for the Gorums sentinel errors, such as `gorums.ErrSendQueueFull`, also inside a `QuorumCallError`.
A scatter call with the wrong number of requests returns `gorums.ErrScatterCount` directly, not inside a `QuorumCallError`; test for it with `errors.Is`.

## Handling Failed Nodes in Configurations

When a quorum call fails, you can create a new configuration that excludes the failed nodes.
The `WithoutErrors` method allows you to filter nodes based on the errors they returned.
It excludes only nodes that have an error in the `QuorumCallError`.
A node that had not replied when the call ended has no error there, so `WithoutErrors` keeps it.
A one-way call differs: `Wait` records the context error for a node that has not yet written the request, so `WithoutErrors` excludes that node.

```go
import (
  "errors"

  "github.com/relab/gorums"
)

// Invoke a quorum call
client := NewStorageClient(config)
state, err := client.ReadQC(ctx, &ReadRequest{}).Majority()
if err != nil {
  if qcErr, ok := errors.AsType[gorums.QuorumCallError](err); ok {
    // Option 1: Exclude all failed nodes
    newConfig := config.WithoutErrors(qcErr)

    // Option 2: Exclude only nodes with specific error types
    // For example, exclude only nodes whose send queue was full
    newConfig = config.WithoutErrors(qcErr, gorums.ErrSendQueueFull)

    // Option 3: Exclude nodes with multiple specific error types
    newConfig = config.WithoutErrors(qcErr,
      gorums.ErrSendQueueFull,
      gorums.ErrStreamDown,
      gorums.ErrNodeClosed,
    )

    // Retry the operation with the new configuration
    state, err = NewStorageClient(newConfig).ReadQC(ctx, &ReadRequest{}).Majority()
  }
}
```

The error type matching uses `errors.Is`, which properly handles wrapped errors.
This allows you to filter nodes based on the underlying cause of their failures, enabling fine-grained control over which nodes to exclude when creating new configurations.

## Refused Streams

A server accepts a stream by sending the `gorums-accepted` response header before any message on it.
A stream sends its response headers only once.
If a gRPC stream interceptor on the server, such as one set with `grpc.StreamInterceptor` in `WithGRPCServerOptions`, has already sent them, the server sends an empty message instead, and the node counts that message as the acceptance.
A server refuses a stream when it ends the stream without accepting it.
For example, a server refuses a peer that fails its identity check (see [Authenticating Peers](#authenticating-peers)), and a server stream interceptor can refuse a client.
A node treats a stream as refused when the stream ends with `codes.Unauthenticated`, `codes.PermissionDenied`, `codes.InvalidArgument`, or `codes.Unimplemented` before the server accepted it.
A node also checks the identity of each server it dials (see [Authenticating Peers](#authenticating-peers)).
If that check fails, no stream opens, and the node treats the failure as a refusal.
A new stream to the same server would fail the same way, so the node fails its calls and waits before it tries again:

| After a refusal             | Behavior                                                                                                                                                                                                                               |
| --------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Calls on the refused stream | Two-way and streaming calls fail with the refusal's status; they are not resent. A one-way call whose send fails on the refused stream also fails with the refusal. A one-way call sent before the refusal arrived counts as sent.     |
| New streams                 | The node backs off: 50 ms after the first refusal, doubling after each further refusal up to 2 s. With eager reconnection, the node opens the next stream when the backoff ends; otherwise, the first call after the backoff opens it. |
| Calls during the backoff    | They fail at once with the refusal.                                                                                                                                                                                                    |
| `Node.LastErr`              | It reports the refusal. A newer error, such as `Unavailable`, may replace it. It reverts to nil once the server accepts a new stream.                                                                                                  |
| Connection state            | A refused stream never counts as connected.                                                                                                                                                                                            |

A node sends its calls on a new stream at once, but it counts the stream as connected only once the server accepts it.
A refused stream ends without the acceptance header:

```mermaid
sequenceDiagram
    participant N as Node
    participant S as Server
    N->>S: open stream, send queued calls
    alt server accepts
        S->>N: headers (gorums-accepted: 1)
        Note over N: stream counts as connected
    else server refuses
        S->>N: refusal status, no gorums-accepted header
        Note over N: stream never counts as connected
    end
```

So a refused peer's `ConnectedPeers` view never includes the refusing server, and `WithPeerChange` reports no up/down pair for it.
Waiting for all peers with `WaitForPeers` and `AllPeersConnected` therefore waits until the server accepts.

A stream that ends with any other status (except `codes.ResourceExhausted`; see [Oversized Requests](#oversized-requests)), or that ends after the server accepted it, is lost, not refused: its two-way calls fail with `ErrStreamDown`, and a later call opens a new stream.
The node sends each call at most once.
The server may have handled a call that fails with `ErrStreamDown`, so a caller that retries the call must tolerate that the request reaches the server's handler twice.
The new stream is an ordering boundary; see [Ordering Across Streams](#ordering-across-streams).

## Oversized Requests

gRPC limits the size of a message.
A client rejects a request larger than its `grpc.MaxCallSendMsgSize`, which is unlimited by default.
A server rejects a request larger than its `grpc.MaxRecvMsgSize`, which is 4 MiB by default.
In both cases, gRPC ends the whole stream with `codes.ResourceExhausted`.

The calls on that stream fail as follows:

* The oversized call fails with `codes.ResourceExhausted`.
* Other two-way and streaming calls still waiting on that stream also fail with `codes.ResourceExhausted`, since the node cannot tell which request was too large.
* A one-way call fails with `codes.ResourceExhausted` only if it exceeds the client's limit. A one-way call that exceeds only the server's limit counts as sent.
* The node stays usable: a later call opens a new stream to the same server.

## Working with Configurations

Below is an example demonstrating how to work with configurations.
These configurations are viewed from the client's perspective, and to actually make quorum calls on these configurations, there must be server endpoints to connect to.
Error handling is omitted for brevity except where the result is used.

In the example below, we simply use fixed quorum sizes.

```go
func ExampleConfigClient() {
  addrs := []string{
    "127.0.0.1:8080",
    "127.0.0.1:8081",
    "127.0.0.1:8082",
  }
  // Create base configuration c1 from addrs, giving |c1| = 3.
  c1, closeFn, err := gorums.NewConfig(
    gorums.NodeList(addrs),
    gorums.WithGRPCDialOptions(
      grpc.WithTransportCredentials(insecure.NewCredentials()),
    ),
  )
  if err != nil {
    log.Fatalln("error creating configuration:", err)
  }
  defer closeFn()

  newAddrs := []string{
    "127.0.0.1:9080",
    "127.0.0.1:9081",
  }
  // Extend c1 with newAddrs; c2 shares c1's connection pool, |c2| = |c1| + |newAddrs| = 5.
  c2, _ := c1.Extend(gorums.NodeList(newAddrs))

  // c3 = nodes in c2 not in c1, giving |c3| = |newAddrs| = 2.
  c3 := c2.Difference(c1)

  // c4 = union of c1 and c3, giving |c4| = |c1| + |c3| = 3+2 = 5.
  c4 := c1.Union(c3)

  // c5 = c1 without its first node, giving |c5| = |c1| - 1 = 2.
  c5 := c1.Remove(c1.NodeIDs()[0])

  // c6 = c2 without c1, giving |c6| = |c2| - |c1| = 5-3 = 2.
  c6 := c2.Difference(c1)

  // Example: Handling quorum call failures and creating a new configuration
  // without failed nodes.
  client := NewStorageClient(c1)
  state, err := client.ReadQC(context.Background(), &ReadRequest{}).Majority()
  if err != nil {
    if qcErr, ok := errors.AsType[gorums.QuorumCallError](err); ok {
      // Create a new configuration excluding all nodes that failed.
      c7 := c1.WithoutErrors(qcErr)

      // Or exclude only nodes with specific error types (e.g., a full send queue).
      c8 := c1.WithoutErrors(qcErr, gorums.ErrSendQueueFull)
    }
  }
}
```

### Node Addresses

The address of a node has one of these forms:

| Address | Connects to |
| --- | --- |
| `node1:9000` or `10.0.0.5:9000` | A TCP port on a host. |
| `unix:///run/node1.sock` | A Unix socket on the same machine. |
| `passthrough:///wss://example.org/node1` | The connection that a custom dialer returns. |

The first form is a host and port.
The host name must resolve when the configuration is built.
The other forms are [gRPC targets](https://github.com/grpc/grpc/blob/master/doc/naming.md), which start with a scheme and `://`.
gRPC resolves a target when it connects to the node.

Each node must have a different address.
Gorums compares targets as text, so two spellings of the same target count as two nodes.

Use a `passthrough` target to connect over another transport.
The dialer receives the endpoint after `passthrough:///`, so each node can have its own URL.
Escape the endpoint with `url.PathEscape`.
gRPC otherwise decodes escaped characters and drops a query, so two URLs that differ only in the query would reach the same server.

For example, a Go program in a browser cannot open a TCP connection, but it can use a WebSocket.
This client uses the [websocket](https://pkg.go.dev/github.com/coder/websocket) package, which the application must add to its own module:

```go
func dialWebSocket(ctx context.Context, endpoint string) (net.Conn, error) {
  ws, _, err := websocket.Dial(ctx, endpoint, nil)
  if err != nil {
    return nil, err
  }
  // The connection must not use ctx, which ends once gRPC has set up the connection.
  return websocket.NetConn(context.Background(), ws, websocket.MessageBinary), nil
}

var targets []string
for _, endpoint := range []string{
  "wss://example.org/gorums?node=1",
  "wss://example.org/gorums?node=2",
} {
  targets = append(targets, "passthrough:///"+url.PathEscape(endpoint))
}
cfg, closeFn, err := gorums.NewConfig(
  gorums.NodeList(targets),
  gorums.WithGRPCDialOptions(grpc.WithContextDialer(dialWebSocket)),
  gorums.WithTransportCredentials(insecure.NewCredentials()), // wss already uses TLS
)
```

The server accepts the WebSocket in an HTTP handler, and passes `Serve` a `net.Listener` that returns the accepted connections.

If the gRPC connection itself uses TLS, set `ServerName` in the `tls.Config` for a `passthrough` target.
gRPC otherwise expects a certificate for the text of the target.

### Closing Configurations

All configurations derived from one `NewConfig` call share one connection pool.
In the example above, `c1` through `c8` share the pool that `NewConfig` created, and `c2` added two nodes to it.
Only the close function that `NewConfig` returned closes the pool.
A derived configuration is a view of the pool and has no `Close` method, so closing one view cannot affect another.
To stop using some nodes, derive a smaller configuration with `Remove` or `Difference`.

The close function closes every node in the pool, including the nodes that `Extend` added.
After the close function returns, calls to the pool's nodes fail with an `Unavailable` "node closed" error.
`Extend` on any configuration in the pool also returns an error.
There is one exception: a node that runs in-process, or that reuses a server's inbound stream, owns no connection, so it stays usable.
The close function is idempotent and safe for concurrent use.
It returns no error, because closing a connection has no failure that a caller can act on.

A `Server` configured with `WithPeers` owns its peer configuration, and `Stop` and `GracefulStop` close it.

### Graceful Shutdown

`Server.GracefulStop` stops the server after it has handled the requests it received.
It first unblocks `WaitForPeers` and `WaitForClients` with `ErrStopped`, so a handler that waits in one of them does not block the shutdown.
It then builds on gRPC's own graceful shutdown:

1. The server refuses new streams and sends each client a GOAWAY, which tells it to stop using the connection.
2. The client stops sending requests on that stream, and closes its side of the stream after the last one.
   The client's gRPC connection opens a new connection for later requests.
   While the server is down, those requests fail with an `Unavailable` error.
3. The server finishes the handlers of the requests it received on that stream, and sends their replies.
   This includes one-way requests, which have no reply, and handlers that called `Release`.
   These handlers run even if the client disconnects after it has closed its side.
4. The server ends the stream.
5. The server ends the streams that it dialed to its peers in the same way, with itself in the client's role.
   This includes the nodes that `Extend` added to `PeerConfig`.
   Each peer handles the server's requests, and the server waits for the handlers of the requests that the peer sent on such a stream, as `WithStreamDedup` peers do.
   Once the server has closed its side, it cannot reply, so the peer's two-way calls on that stream fail with `ErrStreamDown` even if their handlers finish.
6. The server waits for the handlers of the calls that it sent to its own node, through `PeerConfig` or `ConnectedPeers`.
   These handlers run with their caller's context, so `Stop` does not end them.

Later calls on `PeerConfig` fail with `ErrNodeClosed`, with two exceptions.
Calls to the server's own node still run in process.
Calls to a node that borrows a peer's stream under `WithStreamDedup` fail with `ErrStreamDown`, because the server no longer has that stream.

A client cannot answer calls from the server after it has closed its side of a stream.
The server fails such calls with `ErrStreamDown`, including calls whose handlers on the client are still running.
A two-way call whose reply the server dropped, for example because its send queue was full, also fails with `ErrStreamDown` when the stream ends.

`GracefulStop` waits until every handler has returned.
To bound the wait, call `Stop` from another goroutine:

```go
stopped := make(chan struct{})
go func() {
	srv.GracefulStop()
	close(stopped)
}()
select {
case <-stopped:
case <-time.After(10 * time.Second):
	srv.Stop() // ends the streams and cancels the handlers' contexts
}
```

Steps 1 to 4 also apply when a server rotates connections, for example with gRPC's `MaxConnectionAge`, so rotation does not lose one-way requests either.

## Node IDs

Gorums identifies each node with a `gorums.ID`.
The type is an alias for `uint32`, so a value from a protobuf `uint32` field needs no conversion.

### Rules for Node IDs

* ID 0 is reserved.
  It marks a handler-only server and a client that announces no ID.
* With `NodeMap`, the application chooses the ID of each node.
  With `NodeList`, Gorums assigns IDs in sorted address order, starting after the highest ID in the configuration's connection pool, or from 1 for a new pool.
  Processes that list the same addresses in any order thus assign the same IDs.
* With `NodeMapFunc`, the node at position i of the address list gets ID i+1, and a function makes each node, for example with a TLS identity.
  Use it when a node's position in the list is its ID, such as for local test servers.
* `WithPeers` takes the server's own address, and the server takes the ID of the node with that address.
* Servers configured with `WithPeers` must agree on the ID of each peer, because a server announces its own ID when it connects.
* A server assigns IDs from 2^20 upward to back-channel clients, and it skips configured IDs.
* Under `WithStreamDedup`, the peer with the lower ID dials the other.

### Choosing Node IDs

Many protocols number their replicas from 1 to n, and use the number for leader rotation, slice indexes, or signature bit fields.
Use these numbers directly as Gorums IDs:

```go
type replica struct {
  addr string
}

func (r replica) Addr() string { return r.addr }

nodes := map[gorums.ID]replica{
  1: {addr: "10.0.0.1:9000"},
  2: {addr: "10.0.0.2:9000"},
  3: {addr: "10.0.0.3:9000"},
}
srv := gorums.NewServer(
  gorums.WithPeers(myAddr, gorums.NodeMap(nodes), dialOpts...),
)
```

Give each node an explicit ID in the cluster configuration.
Each node passes its own address to `WithPeers`, and `srv.NodeID()` returns the ID of that address.
An explicit ID stays the same when the address list changes.
`NodeList` instead derives the IDs from the address list each time a process starts.
If the list differs between runs, for example because an address was added, the other nodes can get new IDs.
Within one connection pool, a node keeps its ID: `Config.Extend` numbers new addresses after the highest ID in the pool, and the pool keeps the nodes that `Config.Remove` drops, so their IDs are not reused.

### Mapping Application IDs to Node IDs

An application may identify nodes by strings, such as host names or UUIDs.
Then give each node a Gorums ID in the shared cluster configuration, and keep a map in each direction:

```go
type member struct {
  Name    string    // application ID
  ID      gorums.ID // Gorums ID
  Address string
}

func (m member) Addr() string { return m.Address }

byID := make(map[gorums.ID]member)
idOf := make(map[string]gorums.ID)
for _, m := range members {
  byID[m.ID] = m
  idOf[m.Name] = m.ID
}
cfg, closeFn, err := gorums.NewConfig(gorums.NodeMap(byID), dialOpts...)
```

`cfg.Node(idOf[name])` returns the node for an application ID, or nil if the configuration has no such node.
`byID[id].Name` returns the application ID for a Gorums ID.

Nodes that join without a shared configuration can derive their IDs from their names with a hash, so that all nodes compute the same ID without coordination:

```go
func idOf(name string) gorums.ID {
  h := fnv.New32a()
  h.Write([]byte(name))
  return max(h.Sum32(), 1) // ID 0 is reserved
}
```

Two names can hash to the same 32-bit ID; the probability is about one in a million for 100 nodes.
Check for duplicate IDs when you build the node map.
Do not use hashed IDs in a protocol that needs IDs from 1 to n.

### Finding the Sender of a Request

A handler gets the ID of the node that sent a request from `ServerContext.SenderID`.
With `Config.Node`, it can then find the sender's node:

```go
func (srv *storageSrv) WriteQC(ctx gorums.ServerContext, req *WriteRequest) (*WriteResponse, error) {
  if sender := ctx.PeerConfig().Node(ctx.SenderID()); sender != nil {
    log.Printf("write from peer %d at %s", sender.ID(), sender.Address())
  }
  // ...
}
```

`SenderID` identifies the sender as this server knows it:

* a peer configured with `WithPeers` has its configured ID;
* a back-channel client has the ID that this server assigned to it, as in `ConnectedClients()`; the ID changes when the client reconnects;
* a request on a connection that this server dialed has the dialed node's ID;
* a request that this server sends to itself has this server's own ID.

`SenderID` returns 0 for a regular client that announces no ID.
A nonzero ID outside the server's peer configuration is an unknown peer ID.
The server handles a stream that claims an unknown peer ID as follows:

* With TLS peer identities configured through `WithPeers`, the server refuses the stream before any handler runs.
* Without TLS peer identities, the server serves the stream as an untracked client, and handlers see `SenderID` 0.

The sender is the last hop.
When a message travels through several nodes, for example down a tree, `SenderID` identifies the node that forwarded it, not the node where the message started.
Put the origin in the message if the handler needs it.

The sender asserts its ID when it connects.
A server whose peer nodes implement `TLSIdentity` checks the ID of every configured peer; see [Authenticating Peers](#authenticating-peers).
Peer IDs are unauthenticated when the peer nodes do not declare TLS identities.
Even with TLS peer authentication, `SenderID` names only the last hop, so a Byzantine fault-tolerant protocol that forwards messages must still sign them and check the signer.

## Latency-Based Node Selection

Gorums tracks the round-trip latency to each node as an exponentially weighted
moving average, accessible via `node.Latency()`.
This section explains how to use that information to construct faster
sub-configurations, and what to watch out for when doing so.

### The Latency Comparator

`gorums.ByLatency` is a comparator function compatible with `slices.SortFunc` and `Config.Sort`.
The comparator orders nodes ascending by their current latency estimates;
nodes without any measurements (freshly created, never sent traffic) are sorted last.

```go
// Sort all nodes by ascending latency.
sorted := cfg.Sort(gorums.ByLatency)

// Pick the two fastest nodes.
fast2 := cfg.Sort(gorums.ByLatency)[:2]
```

Comparators can be chained for multi-key ordering.
For example, healthy nodes first, then by latency within each group:

```go
sorted := cfg.Sort(func(a, b *gorums.Node) int {
    if r := gorums.ByLastError(a, b); r != 0 {
        return r
    }
    return gorums.ByLatency(a, b)
})
```

### Using a Smaller Fast Configuration

The most practical use of latency-based selection is reducing the quorum size to the fastest subset of nodes.
Sending to fewer nodes lowers tail latency without weakening correctness, as long as the subset still meets your quorum threshold.

```go
const n = 5  // total nodes
const f = 2  // tolerated failures (n = 2f+1)
quorumSize := n/2 + 1  // simple majority for crash-fault tolerance = 3

// Re-derive the fast sub-configuration periodically (see guidance below).
fastCfg := allNodesCfg.Sort(gorums.ByLatency)[:quorumSize]
fastClient := NewStorageClient(fastCfg)

reply, err := fastClient.ReadQC(ctx, ReadRequest_builder{Key: "x"}.Build()).Majority()
```

Combining with error-based filtering is straightforward: drop failed nodes
first, then pick the fastest of those that remain.
`WithoutErrors` can leave fewer than `quorumSize` nodes, so check the length before you slice:

```go
if qcErr, ok := errors.AsType[gorums.QuorumCallError](err); ok {
    healthy := cfg.WithoutErrors(qcErr).Sort(gorums.ByLatency)
    if len(healthy) >= quorumSize {
        fastCfg = healthy[:quorumSize]
    }
}
```

> **Note:** For quorum calls, all nodes in the configuration are contacted —
> the ordering only matters when you slice the result to a subset.
> Sorting a full configuration without slicing has no effect on call latency.

### How Often to Re-Sort

`Sort` returns a snapshot of the ordering at one point in time.
Latency measurements change as network conditions shift; the snapshot does not
auto-update.

As a rule of thumb:

* **Every few seconds** is a reasonable re-sort interval for most deployments.
  A periodic goroutine or a lazy re-sort at the start of each request batch
  both work well.
* **On every single call** is usually unnecessary and wastes allocations.
  Each `Sort` clones the node slice.
* **After a failed quorum call**, always re-evaluate: a node that caused the
  failure should be excluded via `WithoutErrors` before re-sorting.
* **After a topology change** (node added or removed), derive the sub-configuration
  from the new full configuration rather than sorting an outdated one.

A simple periodic refresh pattern using `Config.Watch`:

```go
updates := allNodesCfg.Watch(ctx, 5*time.Second, func(c gorums.Config) gorums.Config {
    return c.Sort(gorums.ByLatency)[:quorumSize]
})
fastCfg := <-updates // initial snapshot, available before the first tick

// In your request loop or a dedicated goroutine, consume updates as they arrive:
for cfg := range updates {
    fastCfg = cfg // ordering changed; start using the new snapshot
}
```

`Watch` calls the derive function every five seconds and emits a new
sub-configuration only when the result changes. The initial snapshot is sent
immediately, so callers always receive a valid configuration without waiting
for the first tick.
When the update channel is full, `Watch` may skip intermediate views.
After the consumer reads the queued view, the next tick sends the latest view if it differs from the last view sent.

### Combining Watch with Error Filtering

To skip failed nodes on every periodic refresh, capture the most recent
`gorums.QuorumCallError` in a mutex-guarded variable and include it in the
derive function:

```go
var mu sync.Mutex
var lastQCErr gorums.QuorumCallError // zero value excludes no nodes

// After each failed quorum call, record the error so the next Watch tick
// can exclude the offending nodes:
//
//   if qcErr, ok := errors.AsType[gorums.QuorumCallError](err); ok {
//       mu.Lock(); lastQCErr = qcErr; mu.Unlock()
//   }

updates := allNodesCfg.Watch(ctx, 5*time.Second, func(c gorums.Config) gorums.Config {
    mu.Lock()
    qcErr := lastQCErr
    mu.Unlock()
    healthy := c.WithoutErrors(qcErr).Sort(gorums.ByLatency)
    return healthy[:min(quorumSize, len(healthy))]
})
```

The zero value of `gorums.QuorumCallError` carries no node errors, so the
initial derive call behaves identically to the pure-latency example above.

### Per-Method Estimates

`node.MethodLatency(method)` returns the node's round-trip estimate for one RPC method, or -1s before the method's first successful response.
The method is the full name used by the generated code, for example `"proto.Storage.ReadQC"`.
To order nodes for one method, write your own comparator:

```go
byRead := func(a, b *gorums.Node) int {
    la := a.MethodLatency("proto.Storage.ReadQC")
    lb := b.MethodLatency("proto.Storage.ReadQC")
    switch {
    case la < 0 && lb < 0:
        return 0
    case la < 0:
        return 1
    case lb < 0:
        return -1
    }
    return cmp.Compare(la, lb)
}
fast := cfg.Sort(byRead)[:quorumSize]
```

A method's estimate includes the time its requests wait for earlier handlers on the same stream.
So a method with a short handler can still have a high estimate when its requests wait behind a slow handler that does not call `ServerContext.Release`.

### Measurement Limits

`Node.Latency()` has several limits that are worth understanding before building
on it:

* **No traffic → no measurement.** The estimate is only updated on successful
  responses. A node that has never received a response returns a negative value.
  `Sort(gorums.ByLatency)` pushes such nodes to the end of the slice, so you
  will not accidentally pick an unmeasured node when slicing the front.

* **Staleness.** If traffic to a node stops, the estimate holds its last
  observed value indefinitely.  A node that appeared fast previously will
  continue to look fast until new responses arrive and update the average,
  even if network conditions have since changed.

* **Slow convergence.** The moving average uses a smoothing factor of 0.2, so each new sample contributes 20% of the estimate.
  After a step change in latency, the estimate reflects about two-thirds of the change after five round trips, and about 90% after ten.
  Short-lived spikes are smoothed away, which is usually desirable but means the estimate lags behind rapid fluctuations.

* **RPC compute time included.** The measurement covers the full round-trip
  from sending the request to receiving the response.  For long-running RPCs,
  server-side processing time is included in the estimate, which means the
  measurement reflects more than just network latency.  In workloads dominated
  by heavy RPCs, this can skew node selection toward nodes with lighter server
  load rather than nodes that are genuinely closer on the network.

* **`Latency()` is per node, not per RPC.** It is a single value for each node,
  shared across all RPC types sent to that node.
  `MethodLatency(method)` gives the estimate for one method; see [Per-Method Estimates](#per-method-estimates).
  For the latency of one call, use the `Latency` field of each `NodeResponse`; see [Per-Node Error Inspection](#per-node-error-inspection).

* **Multicast and unicast calls are not measured.** Only calls that receive
  replies update the latency estimate.  Multicast and
  unicast calls with no response do not contribute measurements, so nodes
  contacted exclusively via these call types will remain unmeasured.

* **The local node has no network.** Calls to a server's own node run in-process.
  Its estimate holds only the queue wait and the handler time, so `ByLatency` usually puts it first.

* **No variance information.** A single average cannot distinguish a stable
  low-latency node from a high-variance node whose average happens to look good.
  If jitter matters for your workload, the built-in estimate is not sufficient
  on its own.
  Collect the `Latency` field of each `NodeResponse` and compute the statistic you need.

### Best Practices

The limitations above can be mitigated with a few straightforward patterns:

* **Keep traffic flowing.** Latency estimates are only updated when RPCs
  complete successfully.  If your application has quiet periods, the estimates
  for idle nodes will become stale.  Scheduling periodic lightweight RPCs
  (such as a ping or a no-op read) ensures that estimates remain fresh even
  when there is no organic traffic.

* **Quorum calls contact all nodes.** Latency-based ordering only improves
  performance when you slice the sorted configuration to a smaller subset.
  Passing a full-size sorted configuration to a quorum call provides no speedup
  because every node in the configuration is contacted regardless of order.

## Nested Quorum Calls with ServerContext.PeerConfig

A server handler (the server method itself) can act as a client and issue its own quorum calls to other nodes.
These are called *nested quorum calls*, because one quorum call triggers another from inside the server handler.

`ServerContext.PeerConfig()` returns the `Config` of the peers configured with `gorums.WithPeers`, backed by connections this server establishes.
This makes it straightforward for a handler to fan out a sub-request to the rest of the cluster.

### Setting Up Peer Tracking

Enable peer tracking for the server at construction time:

```go
gorumsSrv := gorums.NewServer(
    gorums.WithPeers(myAddr, gorums.NodeList(peerAddrs),
        gorums.WithGRPCDialOptions(grpc.WithTransportCredentials(insecure.NewCredentials())),
    ),
)
go gorumsSrv.ListenAndServe()
```

The dial options passed to `WithPeers` apply to the server's outbound connections to its peers.
As with `NewConfig`, they must set transport credentials; otherwise `NewServer` panics.

The `myAddr` is this server's own address, and must be one of `peerAddrs`.
`NodeList` numbers the addresses in sorted order, so every server can pass the same addresses in any order.
The server takes the ID of the node with address `myAddr`; `gorumsSrv.NodeID()` returns it.
This node is included in the configuration returned by `PeerConfig()` so that all quorum thresholds account for the local replica; calls to the local node are served in-process.

`ListenAndServe` listens on `myAddr`, and the host part of `myAddr` selects the interfaces:

| `myAddr` | Listens on | Reason |
| --- | --- | --- |
| `10.0.0.5:9000` | `10.0.0.5:9000` | An IP address binds as given. |
| `localhost:9000` | `localhost:9000` | Local tests stay on the loopback interface. |
| `node1:9000` | `:9000`, every interface | A host can resolve its own name to a loopback address. |

The last rule matters on Debian and Ubuntu, where `/etc/hosts` maps the host's own name to `127.0.1.1` by default.
A listener on `node1:9000` would then accept only loopback connections, while the other hosts dial the address that DNS gives for `node1`.
To listen on a specific interface, give its IP address in the peer list, or create the listener yourself and call `Serve`.
If `myAddr` is a gRPC target, such as `unix:///run/node1.sock`, you must create the listener and call `Serve`; see [Node Addresses](#node-addresses).

Peers appear in `ConnectedPeers()` as connections to them are established.
Use `WaitForPeers` to wait for enough peers to connect before issuing calls.
A handler reads the same view through `ctx.ConnectedPeers()`.

A symmetric server (one that both tracks peers and calls them via `WithPeers`) re-establishes a dropped outbound stream proactively, also while it has nothing to send.
The peer thus reappears in the remote's `ConnectedPeers()` as soon as the stream is back.
This applies to every symmetric outbound stream, with or without `WithStreamDedup`, and to the outbound streams of a client that uses `WithBackChannel`.

The storage example uses `gorums.NewLocalServers`, which calls `WithPeers` automatically for each server.

Register a `WithPeerChange` to react each time the peer configuration changes.
See [Server Configuration Callbacks](#server-configuration-callbacks) for details and an example.

### Writing the Handler

Nested calls follow the rule in [Request Ordering and ServerContext.Release](#request-ordering-and-servercontextrelease): dispatch before `Release` the calls that must stay in FIFO order, and wait for replies after `Release`.
`ReadNestedQC` below calls `Release` first, because the nested reads of different requests may run in any order; the next request starts while the nested calls are in flight.
`WriteNestedMulticast` dispatches its multicast before `Release`, so the peers receive the writes in the order the requests arrived.

A quorum call or a multicast on an empty configuration sends nothing and fails with `gorums.ErrEmptyConfig`.
The `len(config) == 0` checks below return a clearer error for a server that has no peers.

```go
// ReadNestedQC is a quorum-call handler that fans out a nested ReadQC
// to all known connected peers and returns the most recent value.
func (s *storageServer) ReadNestedQC(ctx gorums.ServerContext, req *pb.ReadRequest) (*pb.ReadResponse, error) {
    config := ctx.PeerConfig()
    if len(config) == 0 {
        return nil, fmt.Errorf("read_nested_qc: requires a server peer configuration")
    }
    // Let the next request start while the nested calls are in flight.
    ctx.Release()
    return pb.NewStorageClient(config).ReadQC(ctx, req).Aggregate(newestValue)
}
```

A nested multicast that must keep the order of the writes dispatches before `Release`:

```go
func (s *storageServer) WriteNestedMulticast(ctx gorums.ServerContext, req *pb.WriteRequest) (*pb.WriteResponse, error) {
    config := ctx.PeerConfig()
    if len(config) == 0 {
        return nil, fmt.Errorf("write_nested_multicast: requires server peer configuration")
    }
    relay := pb.NewStorageClient(config).WriteMulticast(ctx, req).Async()
    ctx.Release()
    if err := relay.Wait(); err != nil {
        return nil, fmt.Errorf("write_nested_multicast: %w", err)
    }
    return pb.WriteResponse_builder{New: true}.Build(), nil
}
```

### Sequence Diagram

The following diagram shows the flow for `ReadNestedQC`:

```mermaid
sequenceDiagram
    participant Client
    participant Node A
    participant Node B
    participant Node C

    Client->>Node A: ReadNestedQC(key)
    Note over Node A: ctx.Release()
    Node A->>Node B: ReadQC(key) [nested]
    Node A->>Node C: ReadQC(key) [nested]
    Node B-->>Node A: ReadResponse(value, time)
    Node C-->>Node A: ReadResponse(value, time)
    Note over Node A: pick newest
    Node A-->>Client: ReadResponse(newest value)
```

The client sees a single quorum call, but internally each receiving node fans out to all of its peers and returns the freshest value found across the whole cluster.

## Reverse Direction Calls with ServerContext.ConnectedClients

`ServerContext.ConnectedClients()` returns a `Config` of all currently connected *client peers* — nodes that connected to this server dynamically, rather than being pre-configured with `WithPeers`.
A handler can use this configuration to make outbound calls back towards those clients, reversing the usual direction of communication.

This pattern is particularly useful when clients are behind a firewall and cannot accept inbound connections.
Clients can still initiate outbound connections to a server with a public IP address.
Once a client establishes a connection, the server retains a back-channel stream back to that client, and `ConnectedClients()` includes it as a callable target.
The server can therefore fan out quorum calls to all connected clients without requiring any additional network connections or firewall rules.

A typical setup: each client connects to the server and calls a `Register` RPC to announce itself as ready.
When the server's handler is later invoked — for example, by an external coordinator — it uses `ctx.ConnectedClients()` to fan out the call to all registered clients and aggregate their responses.

### Setting Up the Server

Every `gorums.NewServer()` automatically tracks anonymous client peers that specify node ID 0 in their connection metadata.
No additional option is needed:

```go
gorumsSrv := gorums.NewServer()
```

`ConnectedClients()` is always available and reflects currently connected clients.
If you also need to track known peers with static node IDs, combine with `WithPeers` (mixed mode):

```go
gorumsSrv := gorums.NewServer(
    gorums.WithPeers(myAddr, gorums.NodeList(knownPeers), // static known peers
        gorums.WithGRPCDialOptions(grpc.WithTransportCredentials(insecure.NewCredentials())),
    ),
    // anonymous clients are tracked automatically
)
```

For example, a local test cluster:

```go
servers, stop, err := gorums.NewLocalServers(4, gorums.WithLocalOptions(
    gorums.WithGRPCDialOptions(grpc.WithTransportCredentials(insecure.NewCredentials())),
))
```

### Setting Up the Client

For the server to call back to a client, the client must expose its own method handlers over the same bidirectional stream it opens to the server.
Create a handler-only `*gorums.Server` (no listener, no peers), register any handler methods the server may invoke, and pass it to `gorums.NewConfig` via the `WithBackChannel` dial option.
`WithBackChannel` installs the client as the back-channel request handler automatically:

```go
// Create a handler-only server and register the services that the remote
// server may call back on this client. clientStorage implements pb.StorageServer.
clientSrv := gorums.NewServer()
pb.RegisterStorageServer(clientSrv, &clientStorage{})

// The configuration is used to reach the server(s); WithBackChannel installs
// clientSrv as the back-channel handler on its connections.
config, closeFn, err := gorums.NewConfig(
    gorums.NodeList(serverAddrs),
    gorums.WithBackChannel(clientSrv),
    gorums.WithGRPCDialOptions(grpc.WithTransportCredentials(insecure.NewCredentials())),
)
if err != nil {
    return err
}
defer closeFn()
```

When the remote server dispatches a back-channel call via `ctx.ConnectedClients()`, the call arrives on the same gRPC stream the client opened and is routed to `clientSrv` for dispatch.

The client does **not** need to open a separate listening socket — the handler is served entirely over the existing outbound connection.

### Connecting as an Anonymous Client

A client must announce `NodeID=0` in its connection metadata to be assigned a dynamic node ID by the server and to appear in `ConnectedClients()` for back-channel calls.
Clients behind a firewall typically have no pre-configured node ID, so they connect as anonymous clients.
`WithBackChannel` requires a handler-only server, which has node ID 0, so the client sends `NodeID=0` automatically.
The server assigns it a dynamic ID and includes it in `ConnectedClients()`.
The client can then signal that it is ready to receive calls.
The `Storage` service has no such method, so this example assumes a `Registry` service with a `Register` unicast:

```go
err = pb.NewRegistryNodeClient(serverNode).Register(ctx, &pb.RegisterRequest{}).Send()
```

A server configured with `WithPeers` announces its static node ID instead, and servers with a matching node list put it in their `ConnectedPeers()`, not `ConnectedClients()`.

### Writing the Handler

The handler reads `ctx.ConnectedClients()` to reach all currently connected client peers.
The nested calls follow the rule in [Request Ordering and ServerContext.Release](#request-ordering-and-servercontextrelease); this read calls `Release` first, because its nested calls may run in any order.
A handler may also wait for a connected client before `Release`: the server keeps reading the stream while its dispatch queue has room, so the reply arrives on that same stream.
If that client fills the queue first, the call waits until its context ends; see [Send Queue Capacity and Backpressure](#send-queue-capacity-and-backpressure).

```go
// ReadNestedQC fans out a ReadQC to all clients that have connected.
func (s *storageServer) ReadNestedQC(ctx gorums.ServerContext, req *pb.ReadRequest) (*pb.ReadResponse, error) {
    config := ctx.ConnectedClients()
    if len(config) == 0 {
        return nil, fmt.Errorf("read_nested_qc: no client peers connected")
    }
    ctx.Release()
    return pb.NewStorageClient(config).ReadQC(ctx, req).Aggregate(newestValue)
}
```

The key difference from `ServerContext.PeerConfig()` is the direction of each per-node connection:

| Method                   | Connection direction                            | Typical use case                                   |
| ------------------------ | ----------------------------------------------- | -------------------------------------------------- |
| `ctx.PeerConfig()`       | Outbound (this server dials its peers)          | Static cluster with known membership               |
| `ctx.ConnectedClients()` | Inbound reversed (server calls back to clients) | Clients behind a firewall that connect to a server |

### Sequence Diagram

```mermaid
sequenceDiagram
    participant Coord as Coordinator
    participant Srv as Server
    participant A as Client A
    participant B as Client B
    participant C as Client C

    Note over A,C: Clients are behind a firewall — they initiate outbound connections
    A->>Srv: [connect + Register()]
    B->>Srv: [connect + Register()]
    C->>Srv: [connect + Register()]

    Coord->>Srv: ReadNestedQC(key)
    Note over Srv: ctx.ConnectedClients() = {A, B, C}
    Note over Srv: ctx.Release()
    Srv->>A: ReadQC(key) [back-channel]
    Srv->>B: ReadQC(key) [back-channel]
    Srv->>C: ReadQC(key) [back-channel]
    A-->>Srv: ReadResponse(value, time)
    B-->>Srv: ReadResponse(value, time)
    C-->>Srv: ReadResponse(value, time)
    Note over Srv: pick newest
    Srv-->>Coord: ReadResponse(newest value)
```

The back-channel calls reuse the existing inbound gRPC streams established by the clients, so no additional network connections or firewall rules are needed.

## Tree-Structured Configurations

A `TreeConfig` gives the nodes of a `Config` the positions of a tree, so that a node can disseminate a message to its children, which relay it further, instead of sending it to every node itself.
It is a topology only: it tells you the parent, children, and subtree of each node, and you decide how to use them.

```go
tree, err := gorums.NewTree(cfg, 2) // branching factor 2
if err != nil {
    return err
}
tree.Root()             // the first node of cfg
tree.ChildrenOf(id)     // Config of the direct children; nil for a leaf
tree.ParentOf(id)       // *Node; nil for the root
tree.PathTo(id)         // Config of the ancestors, root first; empty for the root
tree.Subtree(id)        // Config of the node and all its descendants
tree.Level(id)          // edges from the root; the root is at level 0
tree.Height(id)         // edges to the deepest leaf below; a leaf has height 0
tree.IsLeaf(id)
tree.BranchingFactor()  // the branching factor given to NewTree
tree.Rotate(r)          // *TreeConfig over the node order rotated left by r
```

`NewStar(cfg)` builds the tree in which every node other than the root is a child of the root, which is useful as a fallback when a deeper tree cannot be used.

### Shape and positions

The tree is a complete b-ary tree in breadth-first order: every level is full except possibly the last, which is filled from the left.
For branching factor b, the first node of `cfg` is the root, the next b nodes are its children, the next b² nodes are the grandchildren, and so on.
The tree has the smallest depth that holds all the nodes of `cfg`.
Since the last level may be partial, a node near the end may have fewer children than the branching factor.
A branching factor of 1 gives a chain, and a branching factor of at least `len(cfg)-1` gives a star.
`tree.Height(tree.Root().ID())` returns the depth of the tree.
A larger branching factor gives a shallower tree.

The order of `cfg` alone defines the positions; node IDs do not.
Every process that builds a tree for the same system must use the same order, or the processes will disagree about who the parents are.
A configuration lists its nodes in node-ID order, so a tree built directly from it has the node with the lowest ID as its root.
To choose another root, reorder the configuration in the same way on every process.
For example, to give each view a new root, rotate the tree by the view number:

```go
tree, err := gorums.NewTree(cfg, 3) // once
viewTree := tree.Rotate(view)       // a new root in each view
```

`tree.Rotate(r)` returns the tree with the breadth-first order of `tree` rotated by r positions.
A positive r rotates left, so the node r positions after the root becomes the root.
A negative r rotates right.
Rotations compose: `tree.Rotate(a).Rotate(b)` equals `tree.Rotate(a + b)`.
A rotation costs constant memory and time, while n separate `NewTree` calls for the n rotations of an n-node tree take O(n²) memory.

Do not order the nodes by a measure local to one process, such as `Config.Sort(gorums.ByLatency)`.
Each process measures its own latencies, so the processes would build different trees.

A `TreeConfig` is an immutable value and is safe for concurrent use.
The configurations that `Config` and `ChildrenOf` return are views of the tree's node list; do not modify their elements.
To change the tree, build a new one or rotate it; the old and the new tree can be in use at the same time.
This is how a protocol can use a new tree for each view, or fall back to a star after a timeout.

### The root

The root is simply the first node of the configuration, and it is a node like any other: it holds the data and runs the same handlers.
A caller that is not in the configuration starts a tree call by sending to the root, with a one-node configuration, for example `gorums.Config{tree.Root()}`.
The root's handler then relays to `tree.ChildrenOf(root.ID())` like every other internal node, so the root's own work is done too.
Do not start at `tree.ChildrenOf(tree.Root().ID())` from outside: that skips the root, and a call on an empty configuration, which is what `ChildrenOf` returns for a one-node tree, fails with `gorums.ErrEmptyConfig`.
When the process that starts the call is itself the root, it does its local work and then sends to `tree.ChildrenOf(id)` with its own ID.

### Relaying in a Server

A server finds its position with its own node ID, and relays to its children from inside the handler.
The server implementation holds the `TreeConfig`; every server must build it from the same configuration order.
The relay uses the same RPC that the handler serves, so that every hop runs the same handler.
This example relays `WriteMulticast` down the tree, and aggregates `ReadQC` up the tree:

```go
type storageServer struct {
    id   gorums.ID          // this server's node ID
    tree *gorums.TreeConfig // the same tree on every server
    // ...
}

// WriteMulticast stores the value locally and relays it to the children,
// which run this same handler. The store and the relay dispatch happen before
// Release, so every hop keeps the writes in the order the root sent them.
func (s *storageServer) WriteMulticast(ctx gorums.ServerContext, req *pb.WriteRequest) {
    s.store(req)
    children := s.tree.ChildrenOf(s.id)
    if len(children) == 0 {
        return
    }
    relay := pb.NewStorageClient(children).WriteMulticast(ctx, req).Async()
    // Let the next request start while the relay is in progress.
    ctx.Release()
    if err := relay.Wait(); err != nil {
        // handle the error; a one-way call has no reply to carry it
    }
}

// ReadQC returns the newest value among this server and its subtree.
func (s *storageServer) ReadQC(ctx gorums.ServerContext, req *pb.ReadRequest) (*pb.ReadResponse, error) {
    local := s.load(req)
    children := s.tree.ChildrenOf(s.id)
    if len(children) == 0 {
        return local, nil
    }
    ctx.Release()
    remote, err := pb.NewStorageClient(children).ReadQC(ctx, req).Aggregate(newestValue)
    if err != nil {
        return nil, fmt.Errorf("read_qc: %w", err)
    }
    return newer(local, remote), nil
}
```

A server that is also used without a tree needs a separate RPC for the tree variant, because the handler of an RPC cannot know which kind of call it serves.
This is one pattern, and it is a nested call, so it has the properties described in [Nested Quorum Calls with ServerContext.PeerConfig](#nested-quorum-calls-with-servercontextpeerconfig) and [Send Queue Capacity and Backpressure](#send-queue-capacity-and-backpressure):
dispatch a relay that must stay in order before `Release`.
Note that a full dispatch queue can stall a call that waits for a reply before `Release`.
The blocking pattern does not fit a protocol that sends a one-way message to its parent when a timer fires or when its subtree is complete; such a protocol can use `tree.ParentOf(id)` as the destination of a unicast.

### Limits

A tree does not reduce the number of connections.
Gorums opens a stream to every node of a `Config` when the configuration is created, and the tree is built over that full configuration, so every connection stays open, also those that no tree edge uses.
The tree reduces the load on the sender, because a sender addresses only its children and not every node.

A tree has a place in the call path for every node of the configuration; it does not describe failures.
If an internal node is unreachable, the nodes below it receive nothing, and the application decides whether to build a new tree.

The shape is always a complete b-ary tree.
A tree of any other shape, or one that changes as nodes join, is not supported.

The server does not know about the tree.
The server implementation must hold the `TreeConfig` itself.

## Stream Deduplication for Symmetric Peers

Stream deduplication lets symmetric Gorums peers reuse one bidirectional stream for both call directions.
Enable it with the `WithStreamDedup` server option on a server configured with `WithPeers`.
`NewLocalServers` sets up peers and outbound configuration automatically.

Wait for all peers to connect before issuing application calls:

```go
if err := srv.WaitForPeers(ctx, srv.AllPeersConnected); err != nil {
    return err
}
```

`AllPeersConnected` is the condition that every peer is connected, that is, `ConnectedPeers()` holds every node of `PeerConfig()`.
Each pair of peers shares one bidirectional stream, dialed by the pair's lower-ID peer: the outbound node for a lower-ID peer never dials and instead shares the inbound stream that peer establishes.
Calls to a lower-ID peer return `gorums.ErrStreamDown` until that peer has connected; match it with `errors.Is`, including against a node error inside a `QuorumCallError`.
If a shared stream later drops, the lower-ID peer that dialed it re-establishes it automatically, and calls on the sharing side return `gorums.ErrStreamDown` until it returns.
Waiting again is safe.

Configurations and sub-configurations retained before all peers connect remain valid; the shared topology is fixed when a configuration is created.
Calls already in flight while a stream is being replaced may still fail because they are not migrated between streams.

Each `*Node` reports its stream topology: `Node.IsOutbound` is true for a node reached over a stream this process opened, `Node.IsInbound` is true for a node reached over a stream the peer opened, and `Node.IsShared` is true for a node that borrows the stream its lower-ID peer dialed, which holds on the higher-ID side of each deduplicated pair.
These let a symmetric deployment inspect the shared-stream topology.

## Authenticating Peers

Servers configured with `WithPeers` learn each other's node IDs from claims that nobody checks by default.
A server attaches an inbound stream to peer X when the stream announces node ID X.
A server that dials peer X trusts whoever answers at X's address.
So any client that can reach a server can claim to be one of its peers.
Under `WithStreamDedup`, a forged claim for a lower ID also redirects the server's own calls to that peer, because the server sends them over the peer's inbound stream.

To authenticate peers, give the node type passed to `NodeMap` a `TLSIdentity() string` method in addition to `Addr() string`.
Keep the expected certificate identity with the node's address:

```go
type replica struct {
    addr     string
    identity string
}

func (r replica) Addr() string        { return r.addr }
func (r replica) TLSIdentity() string { return r.identity }

nodes := map[gorums.ID]replica{
    1: {"10.0.0.1:9000", "spiffe://relab/node/1"},
    2: {"10.0.0.2:9000", "spiffe://relab/node/2"},
    3: {"10.0.0.3:9000", "spiffe://relab/node/3"},
}
srv := gorums.NewServer(
    gorums.WithPeers(myAddr, gorums.NodeMap(nodes),
        gorums.WithTransportCredentials(dialCreds), // TLS credentials; see below
    ),
)
```

`NodeMap` captures the addresses and identities together.
Later changes to the map or its node values do not affect that source.
`WithPeers` automatically enables identity checks if any captured node implements `gorums.TLSIdentity`; no separate verification option is needed.
Every node in that peer set, including the local node, must then implement the method and return an identity that a certificate can match.
`NewServer` panics if a node lacks an identity, if an identity cannot match any certificate, or if two node IDs have the same identity.
It also panics if the dial options lack `WithTransportCredentials`, because the server could not check the peers it dials.
An empty identity never disables authentication.

```mermaid
flowchart TD
    nodes["Node map with addresses and TLS identities"]
    nodes --> source["NodeMap captures both"]
    source --> server["WithPeers enables authentication"]
    server --> inbound["Check claimed peer ID on inbound streams"]
    server --> outbound["Check dialed peer ID in each TLS handshake"]
```

The inbound check runs once per stream, before a peer's connect callback or handler runs.
The dial-side check runs once per connection, right after the TLS handshake and before the connection carries any stream.
When the server refuses a stream that claims a peer's node ID, the refusal sent to the remote end includes the reason.
When a peer that the server dials fails the check, the reason is in the error of the waiting call.
The checks require mutually authenticated TLS; see [Binding Node IDs to TLS Certificates](#binding-node-ids-to-tls-certificates).

| Stream                                              | Check                                                                                 | When the check fails                                                                                                          |
| --------------------------------------------------- | ------------------------------------------------------------------------------------- | ----------------------------------------------------------------------------------------------------------------------------- |
| Claims the node ID of a configured peer             | Certificate identity matches the claimed ID before the stream is attached to the peer | The stream ends with `codes.Unauthenticated`; no connect callback or handler runs                                             |
| Claims a node ID outside the peer configuration     | None; there is no identity to check                                                   | The stream ends with `codes.Unauthenticated`                                                                                  |
| A connection this server dials to a configured peer | Certificate identity matches the dialed ID, right after the TLS handshake             | The connection closes before any stream opens; calls to the peer fail with `codes.Unauthenticated`, as after a refused stream |
| Claims no peer node ID (a client)                   | None                                                                                  | Served without peer identity checks                                                                                           |

A refused peer's calls to this server fail with `codes.Unauthenticated`.
The peer's `Node.LastErr` for this server reports the reason.
[Refused Streams](#refused-streams) describes how the refused peer backs off, and what its `LastErr` and connection state report meanwhile.
When a peer fails this server's dial-side check, it never receives a stream from this server, so it never counts this server as connected over that connection.

With TLS peer identities, `ServerContext.SenderID` is authenticated for every configured peer, with and without stream deduplication:

| Request arrives on                                    | `SenderID`                  | Checked by          |
| ----------------------------------------------------- | --------------------------- | ------------------- |
| A stream that a configured peer opened to this server | The peer's ID               | The inbound check   |
| A stream that this server opened to a configured peer | The dialed peer's ID        | The dial-side check |
| A back-channel client's stream                        | The ID this server assigned | Not authenticated   |
| A regular client's stream                             | 0                           | Not authenticated   |
| A call this server sends to itself                    | This server's own ID        | No network involved |

`SenderID` names only the last hop.

Address-only node types and `NodeList` preserve the unauthenticated behavior.
Identity metadata enables the checks for a source passed to `WithPeers`.
It also enables the dial-side check for a source passed to `NewConfig` or `Config.Extend`.
A client built that way needs no certificate of its own: it checks the certificate of each server it dials, and a mismatch fails the call with `codes.Unauthenticated`.
It must set its credentials with `WithTransportCredentials`; `NewConfig` returns an error otherwise.
A client whose credentials do not use TLS also fails, because no certificate is verified.
`NewConfig` returns an error if the identities are invalid, with the same rules as `NewServer`.
`Config.Extend` returns an error if the configuration and the new source disagree: one declares identities and the other does not.
A configuration therefore never mixes checked and unchecked nodes.

### Binding Node IDs to TLS Certificates

The value returned by `TLSIdentity()` binds a node ID to a name in the peer's mTLS certificate.
A stream is accepted for that ID only if the TLS handshake verified the remote end's certificate against a trusted CA, and the certificate has a SAN that matches the configured identity.
An identity with a URI scheme, such as `spiffe://relab/node/2`, matches only a URI SAN with the same canonical form.
Any other identity must be a DNS name, and matches only a DNS SAN, without regard to case.
A wildcard DNS SAN never matches, and IP SANs and the certificate's Common Name are never used.
Duplicate identity checks use the same matching rules, since replicas that share an identity could claim each other's IDs.

`NewServer` rejects an identity that no certificate SAN can match:

* a wildcard DNS name, such as `*.relab.example`;
* a network address, such as `10.0.0.1` or `localhost:9000`, which names where a replica listens, not which replica it is;
* text that is not printable ASCII, or that is neither a URI with a scheme nor a DNS name.

Each replica needs its own certificate with:

* a URI SAN or DNS SAN that names the replica, such as `spiffe://relab/node/2`;
* an IP SAN or DNS SAN for the address its peers dial, which standard TLS checks;
* extended key usage for both server and client authentication, because the same certificate serves both directions.

The server must verify client certificates, and its peer connections must present its certificate:

```go
srv := gorums.NewServer(
    gorums.WithGRPCServerOptions(grpc.Creds(credentials.NewTLS(&tls.Config{
        Certificates: []tls.Certificate{cert},
        ClientCAs:    caPool,
        ClientAuth:   tls.VerifyClientCertIfGiven, // clients without a certificate are still served
    }))),
    gorums.WithPeers("10.0.0.2:9000", gorums.NodeMap(nodes), // node 2
        gorums.WithTransportCredentials(credentials.NewTLS(&tls.Config{
            Certificates: []tls.Certificate{cert}, // presented to the peers this server dials
            RootCAs:      caPool,
        })),
    ),
)
```

`WithTransportCredentials` replaces any credentials set with `WithGRPCDialOptions`.
Gorums wraps the credentials for each node, so it can check which replica answers at each address.
A shared `tls.Config` cannot do this alone: gRPC checks the host name, and several replicas can share a host.
A call to a node that fails the check returns an error with code `codes.Unauthenticated` and this text:

```text
connection error: desc = "transport: authentication handshake failed: gorums: node 2 failed verification: certificate has no URI SAN equal to \"spiffe://relab/node/2\""
```

Other TLS failures, such as an untrusted certificate chain, fail the handshake with `codes.Unavailable`, as in plain gRPC.

With `ClientAuth: tls.RequireAndVerifyClientCert`, clients without a certificate are refused as well.
The check is only as strong as the CA pools.
Set `ClientCAs` on the server and `RootCAs` on the dialer to a pool that holds only the cluster's CA; a nil pool means the system roots.
That CA must issue each identity only to its replica.
With `InsecureSkipVerify` on the dialer, or `ClientAuth` set to `tls.RequestClientCert` or `tls.RequireAnyClientCert` on the server, no chain is verified, and every peer connection or stream is refused.

For a local cluster, `NewLocalServers` takes options that differ per server: `WithLocalOptionFunc` takes a function that returns a `ServerOption` or a `DialOption` for a given node ID, such as that server's certificate.
Use `WithLocalNodes` to keep each expected identity with its allocated listener address:

```go
gorums.WithLocalNodes(func(id gorums.ID, addr string) gorums.NodeAddress {
    return replica{
        addr:     addr,
        identity: fmt.Sprintf("spiffe://relab/node/%d", id),
    }
})
```

The factory runs once per node, in increasing ID order, after all listeners have been allocated.
Each returned node must use the supplied listener address.
`NewLocalServers` returns an error and closes the allocated listeners if the node source is invalid.
A nil factory selects address-only nodes.

### Authenticating Clients

Peer identity checks do not authenticate clients that claim no peer ID; the transport and interceptors do:

* To require a certificate from every client, set `ClientAuth: tls.RequireAndVerifyClientCert` in the server's `tls.Config`.
  The handshake then fails before Gorums sees a stream.
* To decide which certificates may connect, use `tls.Config.VerifyConnection`, which runs on every handshake.
* To decide per request, for example to let only peers call a method, use a server interceptor that checks `ctx.PeerConfig().Contains(ctx.SenderID())`.
  A nonzero `SenderID` alone is not enough, because back-channel clients have nonzero IDs that are not authenticated.

## Send Queue Capacity and Backpressure

The per-node send queue defaults to `DefaultSendQueueSize` (4096) entries.
`WithDialSendQueue` sets the capacity for outbound channels, and `WithServerSendQueue` sets it for a server.
All application requests fail with `ErrSendQueueFull` when their destination queue is full.
Admission never waits for space, including for the local self-node, so a stalled destination cannot stop fan-out to the remaining nodes.
Replies to two-way requests follow one of two rules, depending on whether the two nodes send requests to each other.

* Some pairs of nodes send requests in both directions: a server and a peer from `WithPeers`, a server and a client in `ConnectedClients`, and a client that serves back-channel requests and its server.
  Between such nodes, a reply never waits.
  If both nodes waited to send a reply, neither would read the other's messages, and both would stop.
  A reply that does not fit the queue is dropped, and the caller waits until its context ends.
  `Node.DroppedReplies` counts these drops for each node, so a deployment can monitor for sustained backpressure.
* A server sends no requests to any other client.
  A reply to such a client waits for space in the queue, because the wait cannot stop the client from reading.

Sweeps from 64 to 4096 entries showed no throughput difference, so the default rests on failure behavior: it keeps a peer that stops draining for a while from making two-way requests fail, at a cost of about 256 KiB per channel.
Choose a smaller capacity when a smaller backlog is required.
Each queue option panics on a size of 0.

On the receiving side, requests from a stream wait in a dispatch queue while the previous request's handler runs, so that handlers start in arrival order.
`WithServerRecvQueue` sets that queue's capacity per stream; the default is `DefaultRecvQueueSize` (4096).
A queue of zero slots cost up to about 12% of quorum-call throughput at high concurrency in LAN sweeps, and 16 slots recovered nearly all of it, so the larger default is cheap at 8 bytes per slot.
When the queue is full, the server stops reading from the stream until a handler releases or returns.
Replies on that stream then wait too.
A handler that waits for a reply from the sending peer before `Release` waits until its context ends if the peer fills the queue in the meantime.
Dispatch such a call before `Release` and wait for the reply after `Release`, or choose a receive size larger than the number of requests the peer can send while the call is in flight.
An outbound channel queues requests that the peer sends back on its stream the same way, for example a client's back channel or a peer's connection to another peer.
`WithDialRecvQueue` sets that capacity for outbound channels, as `WithServerRecvQueue` does for inbound streams, with the same default.
A server in a peer group passes it through `WithPeers`, together with its other dial options.
