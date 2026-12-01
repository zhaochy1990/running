package api

var displayPhaseLabels = map[string]displayPhaseLabel{
	"recovery":           {name: "恢复期", order: 0},
	"foundation":         {name: "第一阶段·基础期", order: 1},
	"early_quality":      {name: "第二阶段·早期质量期", order: 2},
	"transition_quality": {name: "第三阶段·过渡质量期", order: 3},
	"final_quality":      {name: "第四阶段·最终质量期", order: 4, focus: "巩固比赛专项能力，练习目标比赛配速"},
	"taper":              {name: "赛前减量期", order: 5, focus: "降低训练量、消除疲劳，保留适量的比赛配速刺激"},
}

var displayTaperRoles = map[string]bool{
	"progress": false,
	"absorb":   false,
	"taper":    true,
	"race":     true,
}
