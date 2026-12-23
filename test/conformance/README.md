# Transparency of the gateway in front of a server

In front of a `server` workload the gateway relays: it must change nothing a client can
see. This suite runs one client against a reference server twice, directly and through
the `dhgateway` executable, and compares what the client observed: statuses, headers,
how a body is framed, bodies, trailers, and when the pieces of a stream arrive.

```bash
go test ./test/conformance/
```

It is part of `make test` and of the `Test gateway` workflow.

## HTTP

Run through each interface that relays HTTP: `http`, `openai` and the REST port of
`openinference`.

| Case | What could go wrong in a relay |
|---|---|
| a request with a query, headers and a body | a query that does not parse dropped or reordered, `Host` replaced, headers merged or added |
| a request without a body, and without a user agent | a `User-Agent` or a `Content-Length` invented |
| a path with escapes | `%2F` decoded, the path cleaned |
| a body of unknown length; a request trailer | chunked requests buffered, trailers lost |
| a large upload, a large download | bodies held in memory, or cut |
| an answer that begins while the request is still sent | the rest of the request dropped when the answer begins |
| headers of an answer | several `Set-Cookie` joined, an empty header dropped, `Server` replaced |
| an answer in chunks; a trailer of an answer; a compressed answer | the framing changed, the body decompressed |
| an answer cut short | a part taken for the whole: the client must get an error |
| statuses | a body added to 204 or 304, a redirect followed, `HEAD` answered with a body |
| several requests on one connection | the connection closed after each |
| a stream of events arrives as it is sent | events held back until a buffer fills |
| `Expect: 100-continue` | the body asked for when the server refuses the request |
| an upgrade to a WebSocket | the sub-protocol or the close code lost |
| a client that goes away | the server left working for nobody |

Two differences are by design, and the suite checks them as such:

- A request reaches the server with the peer the gateway saw added to `X-Forwarded-For`,
  and with the trace context of the gateway's span in `traceparent` when telemetry is on
  (the client's own otherwise).
- The gateway accepts HTTP/2 without TLS and speaks HTTP/1.1 to the server, so a client
  can use HTTP/2 with a server that does not have it.

## gRPC

Run through the gRPC port of `openinference`, against a server that has a service the
gateway has no definition of, the health service and reflection.

| Case | What could go wrong in a relay |
|---|---|
| a call with metadata | metadata dropped or joined, binary metadata re-encoded |
| an empty message; a message larger than the default limit | a limit of the gateway in place of the server's |
| a message larger than the workload accepts | the error of the server replaced by one of the gateway |
| a compressed message | compression refused |
| a status with details | the details lost |
| a method, or a service, the workload does not have | answered by the gateway |
| a deadline; no deadline; a deadline that passes | the deadline not carried to the server, or one invented |
| a stream in both directions | messages batched in place of relayed one by one |
| the health service; the reflection service | answered by the gateway about itself |
| a client that cancels | the server left working for nobody |

What the suite and the benchmarks found when this was written, and now pin: request
trailers were not relayed; a gRPC error without a message could reach the client of the
`http` interface as a stream that ends without a status; and an answer that begins
before its request has ended lost the rest of the request over HTTP/1.1.
