package planner

// Summary is a plan in plain data, for plan-only responses and replay.
type Summary struct {
	Scene     string         `json:"scene"`
	Rule      string         `json:"rule,omitempty"`
	Variant   string         `json:"variant,omitempty"`
	Schedules []string       `json:"schedules,omitempty"`
	Switches  []string       `json:"switches,omitempty"`
	BudgetMS  int64          `json:"budget_ms"`
	Priority  string         `json:"priority,omitempty"`
	First     string         `json:"first,omitempty"`
	Stages    []StageSummary `json:"stages"`
}

// StageSummary is one planned stage.
type StageSummary struct {
	Name    string   `json:"name"`
	Order   []string `json:"order,omitempty"`
	Skipped []Skip   `json:"skipped,omitempty"`
	Note    string   `json:"note,omitempty"`
}

// First is the target the plan tries first ("" when nothing is eligible).
func (p *Plan) First() string {
	for _, st := range p.Stages {
		if !st.SkipAll && len(st.Order) > 0 {
			return st.Order[0].Target.Name
		}
	}
	return ""
}

// Summary renders the plan.
func (p *Plan) Summary() Summary {
	s := Summary{Scene: p.Scene.Name, Rule: p.Rule, Variant: p.Variant, Schedules: p.Schedules, Switches: p.Switches,
		BudgetMS: p.Budget.Milliseconds(), Priority: p.Priority, First: p.First()}
	for _, st := range p.Stages {
		ss := StageSummary{Name: st.Stage.Spec.Name, Skipped: st.Skipped, Note: st.SkipNote}
		if !st.SkipAll {
			for _, a := range st.Order {
				ss.Order = append(ss.Order, a.Target.Name)
			}
		}
		s.Stages = append(s.Stages, ss)
	}
	return s
}
