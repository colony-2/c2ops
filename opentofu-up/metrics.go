package main

type metricReport struct {
	Version   int              `json:"version"`
	Mutations []metricMutation `json:"mutations"`
}

type metricMutation struct {
	Name       string            `json:"name"`
	Kind       string            `json:"kind"`
	NumberType string            `json:"number_type"`
	Op         string            `json:"op"`
	Value      int64             `json:"value"`
	Labels     map[string]string `json:"labels"`
}

func (env *Envelope) addMetric(name string, labels map[string]string) {
	if env.Metrics == nil {
		env.Metrics = &metricReport{Version: 1}
	}
	env.Metrics.Mutations = append(env.Metrics.Mutations, metricMutation{
		Name: name, Kind: "counter", NumberType: "int64", Op: "add", Value: 1, Labels: labels,
	})
}
