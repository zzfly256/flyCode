package main

import (
	"context"
	"errors"
	"testing"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

type fakeToolModel struct {
	name  string
	tools []string
}

func (f *fakeToolModel) Generate(context.Context, []*schema.Message, ...model.Option) (*schema.Message, error) {
	return schema.AssistantMessage("from:"+f.name, nil), nil
}

func (f *fakeToolModel) Stream(context.Context, []*schema.Message, ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	return nil, errors.New("not implemented")
}

func (f *fakeToolModel) WithTools(tools []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	clone := *f
	clone.tools = make([]string, 0, len(tools))
	for _, tool := range tools {
		clone.tools = append(clone.tools, tool.Name)
	}
	return &clone, nil
}

type fakeModelBuilder struct {
	calls []modelTarget
	err   error
}

func (b *fakeModelBuilder) build(_ context.Context, target modelTarget) (model.ToolCallingChatModel, error) {
	b.calls = append(b.calls, target)
	if b.err != nil {
		return nil, b.err
	}
	return &fakeToolModel{name: target.choice.Model}, nil
}

func testRouterTarget(provider, name, apiType string) modelTarget {
	return modelTarget{
		choice: modelChoice{Provider: provider, Model: name, APIType: apiType},
	}
}

func TestSwitchableChatModelSwitchRebindsTools(t *testing.T) {
	targets := map[string]modelTarget{
		modelKey("alpha", "deep"): testRouterTarget("alpha", "deep", apiTypeOpenAI),
		modelKey("beta", "plain"): testRouterTarget("beta", "plain", apiTypeClaude),
	}
	builder := &fakeModelBuilder{}
	router := newSwitchableChatModel(&fakeToolModel{name: "initial"}, targets)
	router.build = builder.build

	tools := []*schema.ToolInfo{{Name: "read"}, {Name: "bash"}}
	if _, err := router.WithTools(tools); err != nil {
		t.Fatalf("WithTools: %v", err)
	}
	if err := router.Switch(context.Background(), "alpha", "deep"); err != nil {
		t.Fatalf("Switch: %v", err)
	}
	if len(builder.calls) != 1 || builder.calls[0].choice.Model != "deep" {
		t.Fatalf("builder calls = %+v", builder.calls)
	}

	current, ok := router.current.(*fakeToolModel)
	if !ok {
		t.Fatalf("current type = %T", router.current)
	}
	if current.name != "deep" {
		t.Fatalf("current name = %q, want deep", current.name)
	}
	if got := current.tools; len(got) != 2 || got[0] != "read" || got[1] != "bash" {
		t.Fatalf("current tools = %v, want [read bash]", got)
	}

	msg, err := router.Generate(context.Background(), []*schema.Message{schema.UserMessage("hi")})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if msg.Content != "from:deep" {
		t.Fatalf("Generate content = %q", msg.Content)
	}
}

func TestSwitchableChatModelUnknownModel(t *testing.T) {
	base := &fakeToolModel{name: "initial"}
	router := newSwitchableChatModel(base, map[string]modelTarget{})
	if err := router.Switch(context.Background(), "missing", "model"); err == nil {
		t.Fatal("expected error for unknown model")
	}
	if router.current != base {
		t.Fatal("current model changed after failed switch")
	}
}

func TestSwitchableChatModelBuildFailureKeepsCurrent(t *testing.T) {
	base := &fakeToolModel{name: "initial"}
	targets := map[string]modelTarget{
		modelKey("alpha", "deep"): testRouterTarget("alpha", "deep", apiTypeOpenAI),
	}
	builder := &fakeModelBuilder{err: errors.New("boom")}
	router := newSwitchableChatModel(base, targets)
	router.build = builder.build

	if err := router.Switch(context.Background(), "alpha", "deep"); err == nil {
		t.Fatal("expected build error")
	}
	if router.current != base {
		t.Fatal("current model changed after failed switch")
	}
}
