package proxy

import (
	"bytes"
	"encoding/json"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// inputCheck checks the value of a body field that holds input, and returns
// what in it is not text input the quote can price.
type inputCheck func(value any) (string, bool)

// sessionBodyFields are the top-level fields a session request body may set
// to something other than null, with the check of each one that holds input.
// A field with no check does not add input. Any other field is refused, since
// the quote can only price input it can see in the body: text.
var sessionBodyFields = map[string]inputCheck{
	"messages":     checkItems,
	"input":        checkInput,
	"prompt":       checkPrompt,
	"system":       checkContent,
	"instructions": checkString,
	"suffix":       checkString,
	"tools":        checkTools,

	"model":                  nil,
	fieldMaxTokens:           nil,
	fieldMaxCompletionTokens: nil,
	fieldMaxOutputTokens:     nil,
	"n":                      nil,
	"n_cmpl":                 nil,
	"best_of":                nil,
	"stream":                 nil,
	"stream_options":         nil,
	"temperature":            nil,
	"top_p":                  nil,
	"top_k":                  nil,
	"min_p":                  nil,
	"frequency_penalty":      nil,
	"presence_penalty":       nil,
	"repetition_penalty":     nil,
	"stop":                   nil,
	"stop_sequences":         nil,
	"seed":                   nil,
	"logit_bias":             nil,
	"logprobs":               nil,
	"top_logprobs":           nil,
	"response_format":        nil,
	"text":                   nil,
	"tool_choice":            nil,
	"parallel_tool_calls":    nil,
	"reasoning":              nil,
	"reasoning_effort":       nil,
	"thinking":               nil,
	"verbosity":              nil,
	"truncation":             nil,
	"include":                nil,
	"metadata":               nil,
	"store":                  nil,
	"user":                   nil,
	"safety_identifier":      nil,
	"prompt_cache_key":       nil,
	"service_tier":           checkServiceTier,
	"chat_template_kwargs":   checkTemplateKwargs,
}

// maxTemplateKwargs is the most chat template switches a session request may
// set.
const maxTemplateKwargs = 8

// templateKwargName matches the name of a chat template switch.
var templateKwargName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)

// reservedTemplateKwargs are the chat_template_kwargs names a session request
// may not set: the arguments that choose the template or what it renders,
// the tokenizer's arguments, and its special tokens, which the template
// prints.
var reservedTemplateKwargs = stringSet(
	"chat_template", "tokenize", "tools", "documents",
	"add_generation_prompt", "continue_final_message", "messages",
	"conversation", "model_config", "padding", "truncation",
	"max_length", "return_tensors", "return_dict",
	"return_assistant_tokens_mask", "tokenizer_kwargs", "bos_token",
	"eos_token", "unk_token", "pad_token", "sep_token", "cls_token",
	"mask_token", "additional_special_tokens",
)

// sessionServiceTiers are the service tiers a session request may ask for:
// those not billed above the standard rates the quote prices at.
var sessionServiceTiers = stringSet("auto", "default", "flex", "standard_only")

// sessionItemTypes are the types of a message or input item a session
// request may hold. An item with no type must be a message: it has a role and
// no ID, since a Responses item with an ID and no type refers to a stored
// item.
var sessionItemTypes = stringSet(
	"message", "function_call", "function_call_output",
	"custom_tool_call", "custom_tool_call_output",
)

// sessionItemKeys are the fields a message or input item may set to
// something other than null.
var sessionItemKeys = stringSet(
	"type", "id", "status", "role", "name", "content", "refusal",
	"reasoning", "reasoning_content", "tool_calls", "tool_call_id",
	"function_call", "call_id", "arguments", "output", "input",
	"annotations", "phase", "namespace",
)

// sessionPartTypes are the types of a content part a session request may
// hold: text, and the tool calls, tool results and thinking that hold text.
var sessionPartTypes = stringSet(
	"text", "input_text", "output_text", "refusal", "tool_use",
	"tool_result", "thinking",
)

// sessionPartKeys are the fields a content part may set to something other
// than null.
var sessionPartKeys = stringSet(
	"type", "text", "refusal", "annotations", "logprobs", "cache_control",
	"id", "name", "input", "tool_use_id", "content", "is_error",
	"thinking", "signature", "citations", "caller", "toolset_name",
)

// sessionToolKeys are the fields a tool the client runs may set to something
// other than null, by its type. A tool with no type, or of type custom, may be
// a Messages API custom tool.
var sessionToolKeys = map[string]map[string]bool{
	"": stringSet(
		"name", "description", "input_schema", "cache_control",
		"strict",
	),
	"function": stringSet(
		"type", "function", "name", "description", "parameters",
		"strict",
	),
	"custom": stringSet(
		"type", "name", "description", "format", "input_schema",
		"cache_control", "strict", "custom",
	),
}

// sessionCustomToolKeys are the fields the custom object of a Chat
// Completions custom tool may set to something other than null.
var sessionCustomToolKeys = stringSet("name", "description", "format")

// markdownImage is the start of a markdown image with no alt text, which some
// backends fetch out of the prompt text as an image input.
const markdownImage = "![]("

// unlistedInput reports whether a JSON object body holds input the quote
// cannot price, and returns what does. The quote bounds the prompt by the
// body's size, which bounds only text: a field, item, content part or tool
// that is not listed above is refused, and so is text that holds a markdown
// image. A field set to null is left alone. A body it cannot decode is
// reported as holding such input.
func unlistedInput(body []byte) (string, bool) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()

	var fields map[string]any
	if err := dec.Decode(&fields); err != nil {
		return "the body", true
	}

	for _, key := range slices.Sorted(maps.Keys(fields)) {
		value := fields[key]
		if value == nil {
			continue
		}

		check, ok := sessionBodyFields[key]
		if !ok {
			return key, true
		}
		if check == nil {
			continue
		}
		if found, ok := check(value); ok {
			return found, true
		}
	}

	if found, ok := holdsMarkdownImage(fields); ok {
		return found, true
	}

	return "", false
}

// holdsMarkdownImage reports whether any string value in value holds a
// markdown image.
func holdsMarkdownImage(value any) (string, bool) {
	switch v := value.(type) {
	case string:
		if strings.Contains(v, markdownImage) {
			return "a markdown image", true
		}

	case map[string]any:
		for _, key := range slices.Sorted(maps.Keys(v)) {
			if found, ok := holdsMarkdownImage(v[key]); ok {
				return found, true
			}
		}

	case []any:
		for _, element := range v {
			if found, ok := holdsMarkdownImage(element); ok {
				return found, true
			}
		}
	}

	return "", false
}

// checkString accepts a string.
func checkString(value any) (string, bool) {
	if _, ok := value.(string); !ok {
		return "a field that is not a string", true
	}

	return "", false
}

// checkServiceTier accepts one of the listed service tiers.
func checkServiceTier(value any) (string, bool) {
	if tier, _ := value.(string); !sessionServiceTiers[tier] {
		return "a service tier billed above standard rates", true
	}

	return "", false
}

// checkTemplateKwargs accepts chat_template_kwargs that only switch template
// features: an object of at most maxTemplateKwargs booleans, under names that
// are not reserved. A value of any other kind could put text into the prompt.
func checkTemplateKwargs(value any) (string, bool) {
	kwargs, ok := value.(map[string]any)
	if !ok {
		return "chat_template_kwargs that is not an object", true
	}
	if len(kwargs) > maxTemplateKwargs {
		return "chat_template_kwargs with more than " +
			strconv.Itoa(maxTemplateKwargs) + " keys", true
	}

	for _, key := range slices.Sorted(maps.Keys(kwargs)) {
		name := "chat_template_kwargs key " + strconv.Quote(key)
		if !templateKwargName.MatchString(key) ||
			reservedTemplateKwargs[key] {

			return name, true
		}
		if _, ok := kwargs[key].(bool); !ok {
			return name + " that is not a boolean", true
		}
	}

	return "", false
}

// checkInput accepts a Responses input: a string, or a list of items.
func checkInput(value any) (string, bool) {
	if _, ok := value.(string); ok {
		return "", false
	}

	return checkItems(value)
}

// checkItems accepts a list of messages or input items of the listed types
// and fields, whose content is text.
func checkItems(value any) (string, bool) {
	items, ok := value.([]any)
	if !ok {
		return "a list of items that is not a list", true
	}

	for _, element := range items {
		item, ok := element.(map[string]any)
		if !ok {
			return "an item that is not an object", true
		}

		if found, ok := checkKeys(item, sessionItemKeys); ok {
			return found, true
		}
		itemType := item["type"]
		name, _ := itemType.(string)
		_, hasRole := item["role"].(string)
		switch {
		case itemType == nil && (!hasRole || item["id"] != nil):
			return "an untyped item that is not a message", true

		case itemType != nil && !sessionItemTypes[name]:
			return describeType(itemType), true
		}

		for _, key := range []string{"content", "output"} {
			if content, ok := item[key]; ok {
				if found, ok := checkContent(content); ok {
					return found, true
				}
			}
		}
	}

	return "", false
}

// checkContent accepts content that is null, a string, or a list of content
// parts of the listed types and fields. The text of a list's parts is checked
// for a markdown image as one string, since a backend may join it.
func checkContent(value any) (string, bool) {
	switch value.(type) {
	case nil, string:
		return "", false
	}

	parts, ok := value.([]any)
	if !ok {
		return "content that is not text", true
	}

	var text strings.Builder
	for _, element := range parts {
		part, ok := element.(map[string]any)
		if !ok {
			return "a content part that is not an object", true
		}

		if found, ok := checkKeys(part, sessionPartKeys); ok {
			return found, true
		}
		name, _ := part["type"].(string)
		if !sessionPartTypes[name] {
			return describeType(part["type"]), true
		}

		if content, ok := part["content"]; ok {
			if found, ok := checkContent(content); ok {
				return found, true
			}
		}
		if s, ok := part["text"].(string); ok {
			text.WriteString(s)
		}
	}

	if strings.Contains(text.String(), markdownImage) {
		return "a markdown image", true
	}

	return "", false
}

// checkPrompt accepts a completions prompt: a string, or a list of strings,
// token IDs and lists of token IDs.
func checkPrompt(value any) (string, bool) {
	if _, ok := value.(string); ok {
		return "", false
	}

	elements, ok := value.([]any)
	if !ok {
		return "a prompt that is not text or tokens", true
	}
	for _, element := range elements {
		switch e := element.(type) {
		case string, json.Number:
			continue

		case []any:
			for _, token := range e {
				if _, ok := token.(json.Number); !ok {
					return "a prompt that is not text or " +
						"tokens", true
				}
			}

		default:
			return "a prompt that is not text or tokens", true
		}
	}

	return "", false
}

// checkTools accepts a list of tools the client runs itself: function and
// custom tools, and Messages API custom tools, which have no type but a name.
// Each may set only the fields of its type. A hosted tool adds input the body
// does not hold.
func checkTools(value any) (string, bool) {
	tools, ok := value.([]any)
	if !ok {
		return "a list of tools that is not a list", true
	}

	for _, element := range tools {
		tool, ok := element.(map[string]any)
		if !ok {
			return "a tool that is not an object", true
		}

		// A type that is not a string is checked as no type, whose
		// fields do not include type.
		name, _ := tool["type"].(string)
		keys, ok := sessionToolKeys[name]
		if !ok {
			return describeType(name), true
		}
		if found, ok := checkKeys(tool, keys); ok {
			return found, true
		}
		if _, ok := tool["name"].(string); !ok && name == "" {
			return "a tool with no type or name", true
		}

		// A Chat Completions custom tool holds its fields in an
		// object of its own.
		if custom := tool["custom"]; custom != nil {
			object, ok := custom.(map[string]any)
			if !ok {
				return "custom that is not an object", true
			}
			found, ok := checkKeys(object, sessionCustomToolKeys)
			if ok {
				return found, true
			}
		}
	}

	return "", false
}

// checkKeys reports the first field of object that is not in allowed and is
// set to something other than null.
func checkKeys(object map[string]any, allowed map[string]bool) (string,
	bool) {

	for _, key := range slices.Sorted(maps.Keys(object)) {
		if !allowed[key] && object[key] != nil {
			return key, true
		}
	}

	return "", false
}

// describeType names a type field's value in an error.
func describeType(value any) string {
	if name, ok := value.(string); ok {
		return "type " + name
	}

	return "a type that is not a string"
}

// stringSet returns a set of the given strings.
func stringSet(values ...string) map[string]bool {
	set := make(map[string]bool, len(values))
	for _, value := range values {
		set[value] = true
	}

	return set
}
