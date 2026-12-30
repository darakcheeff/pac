package mcp

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"sync"

	"github.com/darakcheeff/pac/internal/storage"
)

const (
	ProtocolVersion = "2024-11-05"
	ServerName      = "pac-mcp"
	ServerVersion   = "1.1.9"
)

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      any             `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string    `json:"jsonrpc"`
	ID      any       `json:"id"`
	Result  any       `json:"result,omitempty"`
	Error   *rpcError `json:"error,omitempty"`
}

// Server implements a headless stdio JSON-RPC 2.0 MCP server scoped to a single PAC Grant.
type Server struct {
	store   *storage.Store
	grantID string
	outMu   sync.Mutex
	out     io.Writer
}

// NewServer constructs a stdio MCP server bound to store and grantID.
func NewServer(store *storage.Store, grantID string, out io.Writer) *Server {
	return &Server{
		store:   store,
		grantID: grantID,
		out:     out,
	}
}

// RunStdioServer runs the blocking JSON-RPC 2.0 loop over in/out until EOF.
func RunStdioServer(store *storage.Store, grantID string, in io.Reader, out io.Writer) error {
	srv := NewServer(store, grantID, out)
	return srv.Serve(in)
}

func (s *Server) Serve(in io.Reader) error {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)

	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var req rpcRequest
		if err := json.Unmarshal(line, &req); err != nil {
			_ = s.sendError(nil, -32700, fmt.Sprintf("parse error: %v", err))
			continue
		}
		s.handleRequest(&req)
	}
	return scanner.Err()
}

func (s *Server) handleRequest(req *rpcRequest) {
	// JSON-RPC notifications have no ID and must not receive a response
	isNotification := (req.ID == nil)

	switch req.Method {
	case "initialize":
		_ = s.sendResult(req.ID, map[string]any{
			"protocolVersion": ProtocolVersion,
			"capabilities": map[string]any{
				"tools": map[string]any{},
			},
			"serverInfo": map[string]any{
				"name":    ServerName,
				"version": ServerVersion,
			},
		})

	case "notifications/initialized", "notifications/cancelled":
		return

	case "ping":
		if !isNotification {
			_ = s.sendResult(req.ID, map[string]any{})
		}

	case "tools/list":
		_ = s.sendResult(req.ID, map[string]any{
			"tools": toolDefinitions(),
		})

	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			_ = s.sendError(req.ID, -32602, fmt.Sprintf("invalid params: %v", err))
			return
		}
		payload, isErr := s.callTool(params.Name, params.Arguments)
		textBytes, _ := json.MarshalIndent(payload, "", "  ")
		_ = s.sendResult(req.ID, map[string]any{
			"content": []map[string]any{
				{
					"type": "text",
					"text": string(textBytes),
				},
			},
			"isError": isErr,
		})

	default:
		if !isNotification {
			_ = s.sendError(req.ID, -32601, fmt.Sprintf("method not found: %s", req.Method))
		}
	}
}

func (s *Server) sendResult(id any, result any) error {
	return s.writeJSON(rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
	})
}

func (s *Server) sendError(id any, code int, msg string) error {
	return s.writeJSON(rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error:   &rpcError{Code: code, Message: msg},
	})
}

func (s *Server) writeJSON(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	s.outMu.Lock()
	defer s.outMu.Unlock()
	_, err = s.out.Write(data)
	return err
}
