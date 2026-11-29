package extensioncmd

type MetricReport struct {
	Version   int              `json:"version"`
	Mutations []RuleEvaluation `json:"mutations"`
}

type RuleEvaluation struct {
	Name       string            `json:"name"`
	Kind       string            `json:"kind"`
	NumberType string            `json:"number_type"`
	Op         string            `json:"op"`
	Value      int64             `json:"value"`
	Labels     map[string]string `json:"labels"`
}

func (report *MetricReport) ObserveRule(ruleType, result string) {
	for index := range report.Mutations {
		mutation := &report.Mutations[index]
		if mutation.Labels["rule_type"] == ruleType && mutation.Labels["result"] == result {
			mutation.Value++
			return
		}
	}
	report.Version = 1
	report.Mutations = append(report.Mutations, RuleEvaluation{
		Name: "rule_gate_evaluations_total", Kind: "counter", NumberType: "int64", Op: "add", Value: 1,
		Labels: map[string]string{"rule_type": ruleType, "result": result},
	})
}
