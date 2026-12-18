package proxy

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestSessionRequestUnlistedInput checks that a session request whose body
// holds input other than text, which its size does not bound, is refused with
// its charge back before it reaches the backend, while text conversations
// with client tools are served as sent.
func TestSessionRequestUnlistedInput(t *testing.T) {
	refused := map[string]string{
		"inline image": `{"model":"gpt-test","messages":[{"content":[` +
			`{"type":"image_url","image_url":` +
			`{"url":"data:image/png;base64,AAAA"}}]}]}`,
		"inline input image": `{"model":"gpt-test","input":[` +
			`{"role":"user","content":[{"type":"input_image",` +
			`"image_url":"data:image/png;base64,AAAA"}]}]}`,
		"inline audio": `{"model":"gpt-test","messages":[{"content":[` +
			`{"type":"input_audio","input_audio":` +
			`{"data":"AAAA","format":"wav"}}]}]}`,
		"media by uuid": `{"model":"gpt-test","messages":[` +
			`{"content":[{"type":"image_url","image_url":null,` +
			`"uuid":"a"}]}]}`,
		"part with no type": `{"model":"gpt-test","messages":[` +
			`{"content":[{"image_url":{"url":"data:a"}}]}]}`,
		"text part with media field": `{"model":"gpt-test",` +
			`"messages":[{"content":[{"type":"text","text":"a",` +
			`"image_url":{"url":"data:a"}}]}]}`,
		"image in tool result": `{"model":"gpt-test","messages":[` +
			`{"role":"user","content":[{"type":"tool_result",` +
			`"tool_use_id":"t","content":[{"type":"image",` +
			`"source":{"type":"base64","data":"AAAA"}}]}]}]}`,
		"hosted tool call": `{"model":"gpt-test","messages":[` +
			`{"role":"assistant","content":[{"type":` +
			`"server_tool_use","id":"s","name":"web_search",` +
			`"input":{"query":"a"}}]}]}`,
		"images on message": `{"model":"gpt-test","messages":[` +
			`{"role":"user","content":"a","images":["AAAA"]}]}`,
		"item reference": `{"model":"gpt-test","input":[` +
			`{"type":"item_reference","id":"msg_a"}]}`,
		"reasoning item": `{"model":"gpt-test","input":[` +
			`{"type":"reasoning","id":"rs_a","summary":[]}]}`,
		"stored prompt": `{"model":"gpt-test",` +
			`"prompt":{"id":"pmpt_a"}}`,
		"multimodal prompt": `{"model":"gpt-test","prompt":` +
			`[{"prompt_string":"a","multimodal_data":["AAAA"]}]}`,
		"assistant audio": `{"model":"gpt-test","messages":[` +
			`{"role":"assistant","audio":{"id":"audio_a"}}]}`,
		"file ids": `{"model":"gpt-test","file_ids":["file-a"]}`,
		"file search tool": `{"model":"gpt-test","tools":[` +
			`{"type":"file_search","vector_store_ids":["vs"]}]}`,
		"web search tool": `{"model":"gpt-test","tools":[` +
			`{"type":"web_search"}]}`,
		"code interpreter tool": `{"model":"gpt-test","tools":[` +
			`{"type":"code_interpreter","container":` +
			`{"type":"auto"}}]}`,
		"server tool": `{"model":"gpt-test","tools":[{"type":` +
			`"web_search_20250305","name":"web_search"}]}`,
		"web search options": `{"model":"gpt-test",` +
			`"web_search_options":{}}`,
		"request chat template": `{"model":"gpt-test",` +
			`"chat_template":"{{ messages }}"}`,
		"prompt embeds": `{"model":"gpt-test","prompt_embeds":"AAAA"}`,
		"field in other case": `{"model":"gpt-test",` +
			`"Messages":[{"role":"user","content":"a"}]}`,
		"markdown image in text": `{"model":"gpt-test","messages":[` +
			`{"role":"user","content":"![](https://x/a.png)"}]}`,
		"markdown image split across parts": `{"model":"gpt-test",` +
			`"messages":[{"role":"user","content":[` +
			`{"type":"text","text":"!["},` +
			`{"type":"text","text":"](https://x/a.png)"}]}]}`,
		"markdown inline image": `{"model":"gpt-test","prompt":` +
			`"![](data:image/png;base64,AAAA)"}`,
		"markdown image in tool": `{"model":"gpt-test","tools":[` +
			`{"type":"function","function":{"name":"f",` +
			`"description":"![](https://x/a.png)"}}]}`,
		"escaped markdown image": `{"model":"gpt-test","messages":[` +
			`{"role":"user","content":"\u0021[](https://x/a)"}]}`,
		"untyped search tool": `{"model":"gpt-test","tools":[` +
			`{"googleSearch":{}}]}`,
		"untyped code tool": `{"model":"gpt-test","tools":[` +
			`{"codeExecution":{}}]}`,
		"untyped url tool": `{"model":"gpt-test","tools":[` +
			`{"urlContext":{}}]}`,
		"untyped tool with no name": `{"model":"gpt-test","tools":[` +
			`{"description":"d","input_schema":{}}]}`,
		"function tool with hosted field": `{"model":"gpt-test",` +
			`"tools":[{"type":"function","name":"f",` +
			`"container":{"type":"auto"}}]}`,
		"tool type not a string": `{"model":"gpt-test","tools":[` +
			`{"type":1,"name":"f"}]}`,
		"annotation with url": `{"model":"gpt-test","messages":[` +
			`{"role":"assistant","content":"a","annotations":[` +
			`{"type":"url_citation","url_citation":` +
			`{"url":"https://x/a"}}]}]}`,
		"citation with file": `{"model":"gpt-test","messages":[` +
			`{"role":"assistant","content":[{"type":"text",` +
			`"text":"a","citations":[{"type":"file_citation",` +
			`"file_id":"file-a"}]}]}]}`,
		"instructions not a string": `{"model":"gpt-test",` +
			`"instructions":["a"]}`,
		"suffix not a string": `{"model":"gpt-test","suffix":1}`,
		"image in instructions": `{"model":"gpt-test",` +
			`"instructions":[{"type":"input_image",` +
			`"image_url":"data:a"}]}`,
		"image in suffix": `{"model":"gpt-test","suffix":` +
			`{"type":"image","data":"AAAA"}}`,
		"items not a list": `{"model":"gpt-test","messages":` +
			`{"role":"user","content":"a"}}`,
		"item not an object": `{"model":"gpt-test",` +
			`"messages":["a"]}`,
		"image in tool output": `{"model":"gpt-test","input":[` +
			`{"type":"function_call_output","call_id":"c",` +
			`"output":[{"type":"input_image",` +
			`"image_url":"data:a"}]}]}`,
		"content not a list": `{"model":"gpt-test","messages":[` +
			`{"content":{"type":"image_url",` +
			`"image_url":{"url":"data:a"}}}]}`,
		"part not an object": `{"model":"gpt-test","messages":[` +
			`{"content":["a"]}]}`,
		"nested prompt strings": `{"model":"gpt-test",` +
			`"prompt":[["a"]]}`,
		"tools not a list": `{"model":"gpt-test","tools":` +
			`{"type":"function","name":"f"}}`,
		"tool not an object": `{"model":"gpt-test",` +
			`"tools":["web_search"]}`,
		"image in system": `{"model":"gpt-test","system":[` +
			`{"type":"image","source":{"type":"base64",` +
			`"data":"AAAA"}}]}`,
		"untyped item reference": `{"model":"gpt-test","input":[` +
			`{"id":"msg_a"}]}`,
		"item reference with null type": `{"model":"gpt-test",` +
			`"input":[{"type":null,"id":"rs_a"}]}`,
		"many item references": `{"model":"gpt-test","input":[` +
			`{"id":"msg_a"},{"id":"msg_a"},{"id":"msg_a"}]}`,
		"untyped item with an id": `{"model":"gpt-test","input":[` +
			`{"role":"user","content":"a","id":"msg_a"}]}`,
		"untyped item with no role": `{"model":"gpt-test",` +
			`"messages":[{"content":"a"}]}`,
		"priority service tier": `{"model":"gpt-test",` +
			`"messages":[],"service_tier":"priority"}`,
		"scale service tier": `{"model":"gpt-test",` +
			`"messages":[],"service_tier":"scale"}`,
		"unknown service tier": `{"model":"gpt-test",` +
			`"messages":[],"service_tier":"fast"}`,
		"service tier not a string": `{"model":"gpt-test",` +
			`"messages":[],"service_tier":1}`,
		"function body with null type": `{"model":"gpt-test",` +
			`"tools":[{"type":null,"function":{"name":"f"}}]}`,
		"untyped item with a role that is not a string": `{"model":` +
			`"gpt-test","input":[{"role":1,"content":"a"}]}`,
		"item with an empty type": `{"model":"gpt-test","input":[` +
			`{"type":"","role":"user","content":"a"}]}`,
		"chat custom tool with another field": `{"model":` +
			`"gpt-test","tools":[{"type":"custom","custom":` +
			`{"name":"f","container":{"type":"auto"}}}]}`,
		"chat custom tool that is not an object": `{"model":` +
			`"gpt-test","tools":[{"type":"custom","custom":"f"}]}`,
	}
	for name, body := range refused {
		t.Run(name, func(t *testing.T) {
			p, received, settler, sessionPricer := newHoldProxy(
				t, 50,
			)

			response := serveSessionPost(p, body)
			requireRefusedWithChargeBack(
				t, response.Code, http.StatusBadRequest,
				received, settler,
			)
			require.Nil(t, sessionPricer.quotedFields)
		})
	}

	accepted := map[string]string{
		"chat with tool calls": `{"model":"gpt-test","stream":true,` +
			`"messages":[{"role":"system","content":"be brief"},` +
			`{"role":"user","content":[{"type":"text",` +
			`"text":"hi"}]},{"role":"assistant","content":null,` +
			`"tool_calls":[{"id":"c","type":"function",` +
			`"function":{"name":"f","arguments":"{}"}}]},` +
			`{"role":"tool","tool_call_id":"c","content":"ok"}],` +
			`"tools":[{"type":"function","function":{"name":"f",` +
			`"parameters":{"type":"object"}}}],` +
			`"tool_choice":"auto","temperature":0.2}`,
		"responses items": `{"model":"gpt-test","instructions":"x",` +
			`"input":[{"role":"user","content":[{"type":` +
			`"input_text","text":"hi"}]},{"type":"function_call",` +
			`"call_id":"c","name":"f","arguments":"{}"},` +
			`{"type":"function_call_output","call_id":"c",` +
			`"output":"ok"}],"tools":[{"type":"function",` +
			`"name":"f","parameters":{}}],"text":` +
			`{"format":{"type":"text"}},"reasoning":` +
			`{"effort":"low"}}`,
		"responses string input": `{"model":"gpt-test",` +
			`"input":"hi"}`,
		"messages api": `{"model":"gpt-test","max_tokens":10,` +
			`"system":[{"type":"text","text":"x"}],"messages":[` +
			`{"role":"assistant","content":[{"type":"tool_use",` +
			`"id":"t","name":"f","input":{"a":1}}]},` +
			`{"role":"user","content":[{"type":"tool_result",` +
			`"tool_use_id":"t","content":[{"type":"text",` +
			`"text":"ok"}]}]}],"tools":[{"name":"f",` +
			`"input_schema":{"type":"object"}}]}`,
		"completions prompt": `{"model":"gpt-test","prompt":"hi",` +
			`"suffix":"x","stop":["\n"]}`,
		"token prompt": `{"model":"gpt-test","prompt":[[1,2,3]]}`,
		"null unknown field": `{"model":"gpt-test",` +
			`"messages":[],"web_search_options":null}`,
		"markdown image with alt text": `{"model":"gpt-test",` +
			`"messages":[{"role":"user",` +
			`"content":"![a](https://x/a.png)"}]}`,
		"item with null type": `{"model":"gpt-test","input":[` +
			`{"type":null,"role":"user","content":"hi"}]}`,
		"auto service tier": `{"model":"gpt-test","messages":[],` +
			`"service_tier":"auto"}`,
		"default service tier": `{"model":"gpt-test",` +
			`"messages":[],"service_tier":"default"}`,
		"flex service tier": `{"model":"gpt-test","messages":[],` +
			`"service_tier":"flex"}`,
		"standard only service tier": `{"model":"gpt-test",` +
			`"messages":[],"service_tier":"standard_only"}`,
		"chat custom tool": `{"model":"gpt-test","tools":[` +
			`{"type":"custom","custom":{"name":"f",` +
			`"description":"d","format":{"type":"text"}}}]}`,
		"custom tool with strict": `{"model":"gpt-test","tools":[` +
			`{"type":"custom","name":"f","strict":true}]}`,
		"citations without urls": `{"model":"gpt-test",` +
			`"messages":[{"role":"assistant","content":[` +
			`{"type":"text","text":"x","citations":[` +
			`{"type":"char_location","cited_text":"x",` +
			`"document_index":0,"start_char_index":0,` +
			`"end_char_index":1},{"type":` +
			`"search_result_location","source":"s",` +
			`"title":"a","cited_text":"x",` +
			`"search_result_index":0}]}]}]}`,
		"tool result with toolset": `{"model":"gpt-test",` +
			`"messages":[{"role":"user","content":[` +
			`{"type":"tool_result","tool_use_id":"t",` +
			`"toolset_name":"ts","content":"ok"}]}]}`,
		"tools with cache control and strict": `{"model":` +
			`"gpt-test","tools":[{"name":"a","input_schema":{},` +
			`"cache_control":{"type":"ephemeral"}},` +
			`{"type":"function","name":"b","parameters":{},` +
			`"strict":true}]}`,
		"custom tool with input schema": `{"model":"gpt-test",` +
			`"tools":[{"type":"custom","name":"f",` +
			`"input_schema":{},"cache_control":` +
			`{"type":"ephemeral"}}]}`,
		"client tools": `{"model":"gpt-test","tools":[` +
			`{"name":"a","description":"d","input_schema":{},` +
			`"strict":true},{"type":"function","function":` +
			`{"name":"b"}},{"type":"custom","name":"c",` +
			`"description":"d","format":{"type":"text"}}]}`,
		"chat replay": `{"model":"gpt-test","messages":[` +
			`{"role":"user","content":"hi"},{"role":"assistant",` +
			`"content":"hello","refusal":null,"annotations":[]}]}`,
		"chat replay with null fields": `{"model":"gpt-test",` +
			`"messages":[{"role":"user","content":"hi"},` +
			`{"role":"assistant","content":null,"refusal":null,` +
			`"annotations":null,"audio":null,` +
			`"function_call":null,` +
			`"tool_calls":[{"id":"c","type":"function",` +
			`"function":{"name":"f","arguments":"{}"}}],` +
			`"reasoning_content":null},{"role":"tool",` +
			`"tool_call_id":"c","content":"ok"}]}`,
		"messages api replay": `{"model":"gpt-test","max_tokens":10,` +
			`"messages":[{"role":"user","content":"hi"},` +
			`{"role":"assistant","content":[{"type":"text",` +
			`"text":"a","citations":null},{"type":"tool_use",` +
			`"id":"t","name":"f","input":{},"caller":` +
			`{"type":"direct"}}]},{"role":"user","content":[` +
			`{"type":"tool_result","tool_use_id":"t",` +
			`"content":"ok"}]}],"tools":[{"name":"f",` +
			`"input_schema":{"type":"object"}}]}`,
		"responses replay": `{"model":"gpt-test","input":[` +
			`{"role":"user","content":"hi"},{"type":"message",` +
			`"id":"m","role":"assistant","status":"completed",` +
			`"phase":"final_answer","content":[{"type":` +
			`"output_text","text":"x","annotations":[]}]},` +
			`{"type":"function_call","id":"fc","call_id":"c",` +
			`"name":"f","namespace":"n","arguments":"{}",` +
			`"status":"completed"},` +
			`{"type":"function_call_output",` +
			`"call_id":"c","output":"ok"}]}`,
	}
	for name, body := range accepted {
		t.Run(name, func(t *testing.T) {
			p, received, _, _ := newHoldProxy(t, 7)

			response := serveSessionPost(p, body)
			require.Equal(t, http.StatusNoContent, response.Code)
			<-received
		})
	}
}

// TestSessionRequestUnlistedInputNamed checks that the refusal of a session
// request names what in its body is not text input, so the client can tell.
func TestSessionRequestUnlistedInputNamed(t *testing.T) {
	tests := []struct {
		body string
		want string
	}{{
		body: `{"model":"gpt-test","tools":[{"type":"web_search"}]}`,
		want: "type web_search is not text input",
	}, {
		body: `{"model":"gpt-test","chat_template":"x"}`,
		want: "chat_template is not text input",
	}, {
		body: `{"model":"gpt-test","input":[` +
			`{"type":"item_reference","id":"a"}]}`,
		want: "type item_reference is not text input",
	}, {
		body: `{"model":"gpt-test","chat_template_kwargs":` +
			`{"chat_template":true}}`,
		want: `chat_template_kwargs key "chat_template" is not ` +
			`text input`,
	}}
	for _, test := range tests {
		t.Run(test.want, func(t *testing.T) {
			p, _, _, _ := newHoldProxy(t, 50)

			response := serveSessionPost(p, test.body)
			require.Equal(t, http.StatusBadRequest, response.Code)
			require.Contains(t, response.Body.String(), test.want)
		})
	}
}

// TestSessionRequestTemplateKwargs checks that a session request may set
// chat_template_kwargs only to switch template features on or off: a few
// booleans under names that do not choose the template or what it renders.
func TestSessionRequestTemplateKwargs(t *testing.T) {
	body := func(kwargs string) string {
		return `{"model":"gpt-test","messages":[{"role":"user",` +
			`"content":"hi"}],"chat_template_kwargs":` + kwargs +
			`}`
	}
	keys := func(n int) string {
		fields := make([]string, n)
		for i := range fields {
			fields[i] = fmt.Sprintf(`"k%d":true`, i)
		}

		return "{" + strings.Join(fields, ",") + "}"
	}

	refused := map[string]string{
		"string value":           `{"enable_thinking":"yes"}`,
		"number value":           `{"enable_thinking":1}`,
		"null value":             `{"enable_thinking":null}`,
		"nested object":          `{"enable_thinking":{"a":true}}`,
		"list value":             `{"enable_thinking":[true]}`,
		"nine keys":              keys(9),
		"key with a dash":        `{"enable-thinking":true}`,
		"key with a digit first": `{"1thinking":true}`,
		"empty key":              `{"":true}`,
		"long key": `{"` + strings.Repeat("a", 65) +
			`":true}`,
		"not an object": `"enable_thinking"`,
		"list":          `[true]`,
	}
	for _, key := range []string{
		"chat_template", "tokenize", "tools", "documents",
		"add_generation_prompt", "continue_final_message", "messages",
		"conversation", "model_config", "padding", "truncation",
		"max_length", "return_tensors", "return_dict",
		"return_assistant_tokens_mask", "tokenizer_kwargs",
		"bos_token", "eos_token", "unk_token", "pad_token",
		"sep_token", "cls_token", "mask_token",
		"additional_special_tokens",
	} {
		refused["reserved "+key] = `{"` + key + `":true}`
	}
	for name, kwargs := range refused {
		t.Run(name, func(t *testing.T) {
			p, received, settler, sessionPricer := newHoldProxy(
				t, 50,
			)

			response := serveSessionPost(p, body(kwargs))
			requireRefusedWithChargeBack(
				t, response.Code, http.StatusBadRequest,
				received, settler,
			)
			require.Nil(t, sessionPricer.quotedFields)
		})
	}

	accepted := map[string]string{
		"thinking off": `{"enable_thinking":false}`,
		"two switches": `{"enable_thinking":true,"thinking":true}`,
		"eight keys":   keys(8),
		"longest key":  `{"` + strings.Repeat("a", 64) + `":true}`,
		"null":         `null`,
	}
	for name, kwargs := range accepted {
		t.Run(name, func(t *testing.T) {
			p, received, _, _ := newHoldProxy(t, 7)

			response := serveSessionPost(p, body(kwargs))
			require.Equal(t, http.StatusNoContent, response.Code)
			<-received
		})
	}
}
