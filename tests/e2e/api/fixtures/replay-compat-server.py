"""Loopback-only synthetic Responses upstream; no credentials or provider calls.
Run: python3 tests/e2e/api/fixtures/replay-compat-server.py
Point two isolated custom OpenAI providers at http://127.0.0.1:18991.
"""
import json
from http.server import BaseHTTPRequestHandler, HTTPServer

attempts = {}

class Handler(BaseHTTPRequestHandler):
    def log_message(self, *_):
        pass

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers.get("Content-Length", "0"))))
        items = body.get("input", [])
        nonce = json.dumps(items[0].get("content"))
        count = attempts.get(nonce, 0) + 1
        attempts[nonce] = count
        reasoning = next((i for i in items if i.get("type") == "reasoning"), {})
        status = 200
        if reasoning.get("id"):
            status = 400
            result = {"error": {"type": "invalid_request_error", "message": "Referenced reasoning item was not found or has expired."}}
        elif items[0].get("id") != "msg_preserved" or not reasoning.get("summary") or reasoning.get("encrypted_content") != "fixture-ciphertext":
            status = 422
            result = {"error": {"message": "fixture replay content was lost"}}
        else:
            result = {"id": "resp_fixture", "object": "response", "created_at": 1, "status": "completed", "model": body["model"], "output": [{"id": "msg_fixture", "type": "message", "role": "assistant", "status": "completed", "content": [{"type": "output_text", "text": "replay_attempts=" + str(count), "annotations": []}]}], "usage": {"input_tokens": 1, "output_tokens": 1, "total_tokens": 2}}
            attempts.pop(nonce, None)
        stream = status == 200 and body.get("stream")
        payload = json.dumps(result)
        if stream:
            # Compatible upstreams can omit content and return empty truncation.
            # The gateway must normalize these events before returning them.
            events = [
                {"type": "response.created", "sequence_number": 1, "response": {"id": "resp_fixture", "object": "response", "created_at": 1, "status": "in_progress", "model": body["model"], "truncation": "", "output": []}},
                {"type": "response.output_item.added", "sequence_number": 2, "output_index": 0, "item": {"id": "msg_fixture", "type": "message", "role": "assistant"}},
                {"type": "response.completed", "sequence_number": 3, "response": result},
            ]
            payload = "".join("event: " + e["type"] + "\ndata: " + json.dumps(e) + "\n\n" for e in events)
        payload = payload.encode()
        self.send_response(status)
        self.send_header("Content-Type", "text/event-stream" if stream else "application/json")
        self.send_header("Content-Length", str(len(payload)))
        self.end_headers()
        self.wfile.write(payload)

if __name__ == "__main__":
    HTTPServer(("127.0.0.1", 18991), Handler).serve_forever()
