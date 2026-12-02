package cobrowsemask

import (
	"errors"
	"strings"
	"testing"
)

func TestInstallGuardsCurrentAndFutureDocuments(t *testing.T) {
	var methods []string
	call := func(method string, params map[string]any) (map[string]any, error) {
		methods = append(methods, method)
		if method == "Page.addScriptToEvaluateOnNewDocument" {
			if params["source"] != Script || params["runImmediately"] != true {
				t.Fatal("future-document mask was not installed immediately")
			}
			return map[string]any{"identifier": "synthetic"}, nil
		}
		if method == "Runtime.evaluate" {
			return map[string]any{"result": map[string]any{"type": "undefined"}}, nil
		}
		return map[string]any{}, nil
	}
	if err := Install(call); err != nil {
		t.Fatal(err)
	}
	if strings.Join(methods, ",") != "Page.enable,Page.addScriptToEvaluateOnNewDocument,Runtime.evaluate" {
		t.Fatalf("capture mask order = %v", methods)
	}
	for _, selector := range []string{`input[type="password" i]`, `input[autocomplete~="one-time-code" i]`, `textarea[autocomplete~="one-time-code" i]`} {
		if !strings.Contains(Script, selector) {
			t.Fatalf("mask lacks %s", selector)
		}
	}
}

func TestInstallRefusesFailedMask(t *testing.T) {
	for _, failed := range []string{"Page.enable", "Page.addScriptToEvaluateOnNewDocument", "Runtime.evaluate"} {
		t.Run(failed, func(t *testing.T) {
			err := Install(func(method string, _ map[string]any) (map[string]any, error) {
				if method == failed {
					return nil, errors.New("synthetic CDP failure")
				}
				return map[string]any{}, nil
			})
			if err == nil {
				t.Fatal("capture must fail closed")
			}
		})
	}
	if err := Install(func(method string, _ map[string]any) (map[string]any, error) {
		if method == "Runtime.evaluate" {
			return map[string]any{"exceptionDetails": map[string]any{"text": "synthetic"}}, nil
		}
		return map[string]any{}, nil
	}); err == nil {
		t.Fatal("script exception must refuse capture")
	}
}
