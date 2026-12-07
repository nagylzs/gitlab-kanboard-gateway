package kanboard

import "github.com/nagylzs/gitlab-kanboard-gateway/internal/config"

// https://docs.kanboard.org/v1/api/subtask_procedures/

type KbCreateSubtaskParams struct {
	TaskId        int     `json:"task_id"`
	Title         string  `json:"title"`
	UserId        int     `json:"user_id,omitempty"`
	TimeEstimated float64 `json:"time_estimated,omitempty"`
	TimeSpent     float64 `json:"time_spent,omitempty"`
	Status        int     `json:"status,omitempty"` // 0=todo 1=in progress 2=done
}

func CreateSubtask(kbCfg config.KanboardConfig, p KbCreateSubtaskParams) (int, error) {
	return writeId(kbCfg, "createSubtask", p)
}

// KbUpdateSubtaskParams: nil fields are left unchanged. Kanboard refuses the change when
// the subtask does not belong to TaskId.
type KbUpdateSubtaskParams struct {
	Id            int      `json:"id"`
	TaskId        int      `json:"task_id"`
	Title         *string  `json:"title,omitempty"`
	UserId        *int     `json:"user_id,omitempty"`
	TimeEstimated *float64 `json:"time_estimated,omitempty"`
	TimeSpent     *float64 `json:"time_spent,omitempty"`
	Status        *int     `json:"status,omitempty"`
}

func UpdateSubtask(kbCfg config.KanboardConfig, p KbUpdateSubtaskParams) error {
	return writeOk(kbCfg, "updateSubtask", p)
}

func RemoveSubtask(kbCfg config.KanboardConfig, subtaskId int) error {
	return writeOk(kbCfg, "removeSubtask", struct {
		SubtaskId int `json:"subtask_id"`
	}{subtaskId})
}
