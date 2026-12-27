/*
Copyright 2026 Google Inc. All rights reserved.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package websockets

import (
	"io"
	"net/http"
	"os/exec"
	"strings"
	"testing"
)

// fakeBrowser defines the browser APIs that the shim uses and Node.js lacks.
//
// The fake server replies to the first poll with the bytes 00 7f 80 ff.
const fakeBrowser = `
const assert = require('assert');
const sent = [];
let polls = 0;
globalThis.window = globalThis;
window.location = {protocol: 'https:', host: 'proxy.example'};
window.WebSocket = function(url) { this.nativeURL = url; };
window.XMLHttpRequest = class {
  open(method, url) { this.action = url.split('/').pop(); }
  setRequestHeader() {}
  send(body) {
    this.status = 200;
    if (this.action == 'open') {
      this.responseText = JSON.stringify({id: 's', msg: body, v: 1});
    } else if (this.action == 'data') {
      sent.push(...JSON.parse(body));
    } else if (this.action == 'poll') {
      if (polls++ > 0) { return; }
      this.responseText = JSON.stringify([['AH+A/w==']]);
    }
    this.readyState = 4;
    setImmediate(() => this.onreadystatechange());
  }
};
window.FileReader = class {
  addEventListener(name, callback) { this.callback = callback; }
  read(blob, encoding) {
    blob.arrayBuffer().then((buf) => {
      this.result = Buffer.from(buf).toString(encoding);
      this.callback();
    });
  }
  readAsText(blob) { this.read(blob, 'utf8'); }
  readAsBinaryString(blob) { this.read(blob, 'latin1'); }
};
`

func TestClientShim(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	shimBody, err := ShimBody("shim")
	if err != nil {
		t.Fatalf("ShimBody() failed: %v", err)
	}
	resp := &http.Response{
		Header: http.Header{"Content-Type": []string{"text/html"}},
		Body:   io.NopCloser(strings.NewReader("<head>")),
	}
	if err := shimBody(resp); err != nil {
		t.Fatalf("Failed to shim the response body: %v", err)
	}
	html, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("Failed to read the shimmed body: %v", err)
	}
	_, script, _ := strings.Cut(string(html), "<script>")
	script, _, _ = strings.Cut(script, "</script>")

	testCases := []struct {
		name   string
		script string
	}{
		{
			name: "cross_host_uses_native_websocket",
			script: `
const ws = new WebSocket('wss://other.example/ws');
assert.strictEqual(ws.nativeURL, 'wss://other.example/ws');
`,
		},
		{
			name: "receives_binary_as_blob",
			script: `
new WebSocket('wss://proxy.example/ws').onmessage = async (e) => {
  assert.deepStrictEqual([...new Uint8Array(await e.data.arrayBuffer())], [0, 127, 128, 255]);
  console.log('DONE');
};
`,
		},
		{
			name: "receives_binary_as_arraybuffer",
			script: `
const ws = new WebSocket('wss://proxy.example/ws');
ws.binaryType = 'arraybuffer';
ws.onmessage = (e) => {
  assert.ok(e.data instanceof ArrayBuffer);
  assert.deepStrictEqual([...new Uint8Array(e.data)], [0, 127, 128, 255]);
  console.log('DONE');
};
`,
		},
		{
			name: "sends_binary",
			script: `
const ws = new WebSocket('wss://proxy.example/ws');
ws.onopen = () => {
  ws.send(new Uint8Array([0, 127, 128, 255]));
  ws.send('text');
};
process.on('exit', () => {
  assert.deepStrictEqual(sent, [{id: 's', msg: ['AH+A/w==']}, {id: 's', msg: 'text'}]);
});
`,
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			out, err := exec.Command(node, "-e", fakeBrowser+script+testCase.script).CombinedOutput()
			if err != nil {
				t.Fatalf("The shim script failed: %v\n%s", err, out)
			}
			if strings.Contains(testCase.script, "DONE") && !strings.Contains(string(out), "DONE") {
				t.Errorf("The message handler did not complete:\n%s", out)
			}
		})
	}
}
