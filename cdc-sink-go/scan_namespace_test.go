package main

import "testing"

func TestParseTasksUsesDestinationNamespace(t *testing.T) {
	// 1. empty dest_schema falls back to destination.connection_config.namespace="fusion"
	task1 := `{"type":"cdc_transform","dest_schema":"","dest_table":"orders","primary_key":"_id","destination":{"connector_type":"iceberg","connection_config":{"namespace":"fusion"}},"events":[{"op":"c","pk":{"_id":"1"},"after":{"_id":"1"}}]}`
	out, _, err := ParseTasks([]string{task1})
	if err != nil {
		t.Fatalf("ParseTasks failed: %v", err)
	}
	tb, ok := out["fusion.orders"]
	if !ok || tb.Schema != "fusion" {
		t.Fatalf("expected fusion.orders, got %+v", out)
	}

	// 2. empty dest_schema and no destination namespace defaults to "public"
	task2 := `{"type":"cdc_transform","dest_schema":"","dest_table":"orders","primary_key":"_id","destination":{},"events":[{"op":"c","pk":{"_id":"2"},"after":{"_id":"2"}}]}`
	out2, _, err := ParseTasks([]string{task2})
	if err != nil {
		t.Fatalf("ParseTasks failed: %v", err)
	}
	if _, ok := out2["public.orders"]; !ok {
		t.Fatalf("expected public.orders, got %+v", out2)
	}

	// 3. explicit dest_schema (including "public" on existing streams) is preserved
	task3 := `{"type":"cdc_transform","dest_schema":"public","dest_table":"orders","primary_key":"_id","destination":{"connection_config":{"namespace":"fusion"}},"events":[{"op":"c","pk":{"_id":"3"},"after":{"_id":"3"}}]}`
	out3, _, err := ParseTasks([]string{task3})
	if err != nil {
		t.Fatalf("ParseTasks failed: %v", err)
	}
	if _, ok := out3["public.orders"]; !ok {
		t.Fatalf("expected public.orders preserved, got %+v", out3)
	}
}
