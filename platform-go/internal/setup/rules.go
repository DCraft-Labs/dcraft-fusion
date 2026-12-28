package setup

import (
	"context"
	"fmt"
	"net/http"
)

func (a *Applier) rule(ctx context.Context, w TableRule, was any) error {
	body := map[string]any{"table_ref": w.Table, "connection_id": nil, "destination_id": nil, "person_key": none(w.PersonKey), "region": none(w.Region),
		"retention_days": nil, "upkeep": map[string]any{}}
	if w.Connection != "" {
		id := a.Now.ids[kindConnection+"/"+w.Connection]
		if id == "" {
			return fmt.Errorf("there is no connection %q", w.Connection)
		}
		body["connection_id"] = id
	}
	if w.Destination != "" {
		id := a.Now.ids[kindDestination+"/"+w.Destination]
		if id == "" {
			return fmt.Errorf("there is no destination %q", w.Destination)
		}
		body["destination_id"] = id
	}
	if w.RetentionDays > 0 {
		body["retention_days"] = w.RetentionDays
	}
	body["upkeep"] = map[string]any{}
	if old, ok := was.(TableRule); ok {
		body["upkeep"] = merged(old.Upkeep, w.Upkeep)
	} else if w.Upkeep != nil {
		body["upkeep"] = w.Upkeep
	}
	return a.C.Do(ctx, http.MethodPut, "/platform/table-rules", body, nil)
}

func none(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func merged(old, new map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range old {
		out[k] = v
	}
	for k, v := range new {
		out[k] = v
	}
	return out
}

func (a *Applier) comparison(ctx context.Context, c Change, w Comparison, id string) error {
	if c.Action == Modify && len(c.Fields) == 1 && c.Fields[0].Field == "off" {
		return a.C.Do(ctx, http.MethodPatch, "/proofs/schedules/"+id, map[string]any{"enabled": !w.Off}, nil)
	}
	body, err := a.comparisonBody(w)
	if err != nil {
		return err
	}
	body["every_hours"], body["enabled"] = w.EveryHours, !w.Off
	if err := a.C.Do(ctx, http.MethodPost, "/proofs/schedules", body, nil); err != nil || c.Action == Create {
		return err
	}
	return a.C.Do(ctx, http.MethodDelete, "/proofs/schedules/"+id, nil, nil) // the new one took its place
}

func (a *Applier) comparisonBody(w Comparison) (map[string]any, error) {
	id := a.Now.ids[kindConnection+"/"+w.Connection]
	if id == "" {
		return nil, fmt.Errorf("there is no connection %q", w.Connection)
	}
	body := map[string]any{"connection_id": id, "table_ref": w.Table, "repair": w.Repair}
	if len(w.Recent) > 0 {
		body["recent"] = w.Recent
	}
	if len(w.Other) > 0 {
		other := merged(w.Other, nil)
		name := str(other["destination"])
		delete(other, "destination")
		if other["destination_id"] = a.Now.ids[kindDestination+"/"+name]; other["destination_id"] == "" {
			return nil, fmt.Errorf("there is no destination %q", name)
		}
		body["other"] = other
	}
	return body, nil
}
