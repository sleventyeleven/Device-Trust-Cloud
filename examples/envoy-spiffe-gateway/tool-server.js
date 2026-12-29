// Mock upstream "tool" server for the Envoy SPIFFE gateway PoC.
//
// It stands in for whatever the agent is actually allowed to call (a file
// tool, an MCP server, an internal API). It does NOT do any auth of its own:
// by the time a request reaches here, Envoy has already (a) terminated mTLS
// and proven the caller holds a valid SVID that chains to our CA, and (b)
// authorized the specific tool route against the caller's SPIFFE ID via RBAC.
// The upstream just does the work and echoes who called it.
//
// Node built-in http only - zero dependencies, so it runs in a stock node
// image with nothing installed.
const http = require("http");

const server = http.createServer((req, res) => {
  const tool = req.url.split("?")[0];
  const body = JSON.stringify({
    ok: true,
    tool,
    method: req.method,
    note: "reached the upstream tool - Envoy allowed this call",
  });
  res.writeHead(200, { "content-type": "application/json" });
  res.end(body + "\n");
});

server.listen(8080, () => console.log("mock tool upstream listening on :8080"));
