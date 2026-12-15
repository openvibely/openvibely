package geminiclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestArgumentAssemblyValues(t *testing.T) {
	tests := []struct {
		name    string
		updates []string
		want    string
	}{
		{"empty Unicode nested and multiple paths", []string{
			`{"partialArgs":[{"jsonPath":"$.items[0].text","stringValue":"","willContinue":true},{"jsonPath":"$.other","stringValue":"α","willContinue":true}],"willContinue":true}`,
			`{"partialArgs":[{"jsonPath":"$.items[0].text","stringValue":"世","willContinue":true},{"jsonPath":"$.other","stringValue":"","willContinue":true}],"willContinue":true}`,
			`{"partialArgs":[{"jsonPath":"$.items[0].text","stringValue":"界"},{"jsonPath":"$.other","stringValue":"🙂"}]}`,
		}, `{"items":[{"text":"世界"}],"other":"α🙂"}`},
		{"noncontinued replacement", []string{
			`{"partialArgs":[{"jsonPath":"$.text","stringValue":"old","willContinue":true}],"willContinue":true}`,
			`{"partialArgs":[{"jsonPath":"$.text","stringValue":" prefix"}],"willContinue":true}`,
			`{"partialArgs":[{"jsonPath":"$.text","stringValue":"new"}]}`,
		}, `{"text":"new"}`},
		{"Args tree replacement", []string{
			`{"partialArgs":[{"jsonPath":"$.keep","stringValue":"a","willContinue":true},{"jsonPath":"$.replace","stringValue":"old","willContinue":true}],"willContinue":true}`,
			`{"partialArgs":[{"jsonPath":"$.keep","stringValue":"b","willContinue":true},{"jsonPath":"$.replace","stringValue":" prefix","willContinue":true}],"willContinue":true}`,
			`{"args":{"keep":"reset","replace":"new","number":42},"partialArgs":[{"jsonPath":"$.keep","stringValue":"c"},{"jsonPath":"$.replace","stringValue":" suffix"}]}`,
		}, `{"keep":"resetc","replace":"new suffix","number":42}`},
		{"Args removes omitted buffered fields", []string{
			`{"partialArgs":[{"jsonPath":"$.keep","stringValue":"a","willContinue":true}],"willContinue":true}`,
			`{"partialArgs":[{"jsonPath":"$.keep","stringValue":"b"}],"willContinue":true}`,
			`{"args":{"other":"updated"}}`,
		}, `{"other":"updated"}`},
		{"escaped strings and scalar siblings", []string{
			`{"partialArgs":[{"jsonPath":"$.items[1]","stringValue":"\"\\\n","willContinue":true}],"willContinue":true}`,
			`{"partialArgs":[{"jsonPath":"$.items[1]","stringValue":"世\t界"},{"jsonPath":"$.number","numberValue":42},{"jsonPath":"$.bool","boolValue":true},{"jsonPath":"$.null","nullValue":null}]}`,
		}, `{"items":[null,"\"\\\n世\t界"],"number":42,"bool":true,"null":null}`},
		{"replace ancestor", []string{
			`{"partialArgs":[{"jsonPath":"$.obj.text","stringValue":"old","willContinue":true}],"willContinue":true}`,
			`{"partialArgs":[{"jsonPath":"$.obj.text","stringValue":" prefix"}],"willContinue":true}`,
			`{"args":{"obj":{"text":"new"}}}`,
		}, `{"obj":{"text":"new"}}`},
		{"alias selector replaces buffer", []string{
			`{"partialArgs":[{"jsonPath":"$.text","stringValue":"old","willContinue":true}],"willContinue":true}`,
			`{"partialArgs":[{"jsonPath":"$.text","stringValue":" prefix","willContinue":true}],"willContinue":true}`,
			`{"partialArgs":[{"jsonPath":"$[\"text\"]","stringValue":"new"},{"jsonPath":"$.text","stringValue":" suffix"}]}`,
		}, `{"text":"new suffix"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var a callAssembler
			var r turnResult
			for _, update := range tt.updates {
				var call FunctionCall
				if err := json.Unmarshal([]byte(update), &call); err != nil {
					t.Fatal(err)
				}
				call.ID, call.Name = "c", "write"
				if err := a.add(&r, Part{FunctionCall: &call}); err != nil {
					t.Fatal(err)
				}
			}
			if len(a.pending) != 0 {
				t.Fatal("completed call retained argument buffers")
			}
			var got, want any
			if err := json.Unmarshal(r.parts[0].FunctionCall.Args, &got); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(tt.want), &want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("got %#v want %#v", got, want)
			}
		})
	}
}

func TestArgumentAssemblyInvalidContinuation(t *testing.T) {
	for _, test := range []struct{ name, first, last string }{
		{"number to string", `{"numberValue":1}`, `{"stringValue":"x"}`},
		{"string to number", `{"stringValue":"x"}`, `{"numberValue":1}`},
		{"buffer to boolean", `{"stringValue":"x"}`, `{"boolValue":true}`},
		{"incomplete terminal string", `{"stringValue":"x"}`, `{"stringValue":"y","willContinue":true}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			var a callAssembler
			var r turnResult
			add := func(value string, more bool) error {
				var d PartialArg
				if err := json.Unmarshal([]byte(value), &d); err != nil {
					t.Fatal(err)
				}
				d.JSONPath = "$.text"
				if more {
					d.WillContinue = true
				}
				return a.add(&r, Part{FunctionCall: &FunctionCall{ID: "c", PartialArgs: []PartialArg{d}, WillContinue: more}})
			}
			if err := add(test.first, true); err != nil {
				t.Fatal(err)
			}
			if test.name == "buffer to boolean" {
				if err := add(`{"stringValue":"y"}`, true); err != nil {
					t.Fatal(err)
				}
			}
			if err := add(test.last, false); err == nil {
				t.Fatal("accepted invalid continuation")
			}
			if len(r.parts[0].FunctionCall.Args) != 0 {
				t.Fatal("exposed incomplete arguments")
			}
		})
	}
}

func TestArgumentAssemblyInterleavedSegments(t *testing.T) {
	var a callAssembler
	var r turnResult
	first := `data: {"candidates":[{"content":{"parts":[{"functionCall":{"id":"a","name":"write","partialArgs":[{"jsonPath":"$.text","stringValue":"a","willContinue":true}],"willContinue":true},"thoughtSignature":"sig-a"},{"functionCall":{"id":"b","name":"write","partialArgs":[{"jsonPath":"$.text","stringValue":"b","willContinue":true}],"willContinue":true}}]},"finishReason":"MAX_TOKENS","continuationToken":"token"}]}` + "\n\n"
	second := `data: {"candidates":[{"content":{"parts":[{"functionCall":{"id":"b","partialArgs":[{"jsonPath":"$.text","stringValue":"B"}]},"thoughtSignature":"sig-b"},{"functionCall":{"id":"a","partialArgs":[{"jsonPath":"$.text","stringValue":"A"}]}}]},"finishReason":"STOP"}]}` + "\n\n"
	if err := parseStreamInto(strings.NewReader(first), nil, nil, &r, &a); err != nil {
		t.Fatal(err)
	}
	if len(a.pending) != 2 || r.continuationToken != "token" {
		t.Fatal("lost pending calls")
	}
	if err := parseStreamInto(strings.NewReader(second), nil, nil, &r, &a); err != nil {
		t.Fatal(err)
	}
	if len(a.pending) != 0 || len(r.parts) != 2 {
		t.Fatal("retained pending calls")
	}
	for i, want := range []string{`{"text":"aA"}`, `{"text":"bB"}`} {
		if string(r.parts[i].FunctionCall.Args) != want || r.parts[i].ThoughtSignature != []string{"sig-a", "sig-b"}[i] {
			t.Fatalf("part=%+v", r.parts[i])
		}
	}
}

func TestIncompleteArgumentsNeverExecute(t *testing.T) {
	for _, mode := range []string{"terminal", "incomplete string", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sse(w, `{"candidates":[{"content":{"parts":[{"functionCall":{"id":"c","name":"write_file","partialArgs":[{"jsonPath":"$.content","stringValue":"a","willContinue":true}],"willContinue":true}}]}}]}`,
					`{"candidates":[{"content":{"parts":[{"functionCall":{"id":"c","partialArgs":[{"jsonPath":"$.content","stringValue":"b","willContinue":true}],"willContinue":true}}]}}]}`)
				switch mode {
				case "cancel":
					sse(w, `{"candidates":[{"content":{"parts":[{"text":"cancel now"}]}}]}`)
					w.(http.Flusher).Flush()
					<-r.Context().Done()
				case "incomplete string":
					sse(w, `{"candidates":[{"content":{"parts":[{"functionCall":{"id":"c"}}]},"finishReason":"STOP"}]}`)
				default:
					sse(w, `{"candidates":[{"finishReason":"STOP"}]}`)
				}
			}))
			defer server.Close()
			c := NewWithAPIKey("key")
			c.SetBaseURL(server.URL)
			executions := 0
			_, err := c.Send(ctx, "write", &Options{Model: "gemini-3.8-flash", OnText: func(string) {
				if mode == "cancel" {
					cancel()
				}
			}, ToolExecutor: func(context.Context, string, json.RawMessage) (string, bool, error) {
				executions++
				return "", false, nil
			}})
			if err == nil || executions != 0 {
				t.Fatalf("err=%v executions=%d", err, executions)
			}
			if mode == "cancel" && !errors.Is(err, context.Canceled) {
				t.Fatalf("expected cancellation: %v", err)
			}
		})
	}
}

func TestArgumentAssemblyReusesCompletedID(t *testing.T) {
	var a callAssembler
	var r turnResult
	for _, prefix := range []string{"first", "second"} {
		for i, piece := range []string{prefix, " ", "call"} {
			more := i < 2
			if err := a.add(&r, Part{FunctionCall: &FunctionCall{
				ID: "reused", Name: "write", WillContinue: more,
				PartialArgs: []PartialArg{{JSONPath: "$.text", StringValue: &piece, WillContinue: more}},
			}}); err != nil {
				t.Fatal(err)
			}
		}
		if len(a.pending) != 0 {
			t.Fatal("completed call retained state")
		}
	}
	if len(r.parts) != 2 {
		t.Fatalf("got %d calls", len(r.parts))
	}
	for i, want := range []string{`{"text":"first call"}`, `{"text":"second call"}`} {
		if string(r.parts[i].FunctionCall.Args) != want {
			t.Fatalf("call %d: got %s want %s", i, r.parts[i].FunctionCall.Args, want)
		}
	}
}
