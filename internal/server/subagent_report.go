package server

import (
	"database/sql"
	"fmt"
)

type childReport struct {
	text       string
	item       any
	attributed bool
	notice     bool
}

const taskReportSources = `WITH assistant AS (
 SELECT turn_item_id,ordinal,json_extract(payload_json,'$.messageId') mid,json_extract(payload_json,'$.text') text
 FROM orchestration_v2_projection_turn_items WHERE thread_id=?1 AND run_id=?2 AND type='assistant_message' AND length(trim(json_extract(payload_json,'$.text'),?3))>0 ORDER BY ordinal DESC LIMIT 1
 ), msg AS (
 SELECT message_id,json_extract(payload_json,'$.text') text FROM orchestration_v2_projection_messages
 WHERE thread_id=?1 AND run_id=?2 AND role='assistant' AND length(trim(json_extract(payload_json,'$.text'),?3))>0
 ORDER BY message_id=(SELECT mid FROM assistant) DESC,updated_at DESC,created_at DESC,message_id LIMIT 1
 ), failure AS (
 SELECT turn_item_id,ordinal,json_extract(payload_json,'$.failure.message') text FROM orchestration_v2_projection_turn_items
 WHERE ?4='failed' AND thread_id=?1 AND run_id=?2 AND type='error' ORDER BY ordinal DESC LIMIT 1
 ), notice AS (
 SELECT turn_item_id,json_extract(payload_json,'$.message') text FROM orchestration_v2_projection_turn_items
 WHERE thread_id=?1 AND run_id=?2 AND turn_item_id IN (?5,?6) AND type IN ('system_notice','run_interrupt_result') ORDER BY ordinal,turn_item_id LIMIT 1
 )`

func reportForRun(tx *sql.Tx, run object, outcome string) (childReport, error) {
	var text, item, message, failure, notice, model *string
	prefix := "turn-item:run:" + launchIDPart(rawString(run, "id")) + ":signal:"
	err := tx.QueryRow(taskReportSources+`
 SELECT CASE WHEN NOT EXISTS(SELECT 1 FROM failure) OR (SELECT ordinal FROM assistant)<(SELECT ordinal FROM failure)
 THEN coalesce((SELECT text FROM msg),(SELECT text FROM assistant)) END,
 coalesce((SELECT turn_item_id FROM failure),(SELECT turn_item_id FROM assistant)),(SELECT message_id FROM msg),(SELECT text FROM failure),
 (SELECT text FROM notice),
 (SELECT json_extract(payload_json,'$.model') FROM orchestration_v2_projection_provider_turns WHERE thread_id=?1 AND run_attempt_id=?7 ORDER BY ordinal DESC LIMIT 1)`,
		run["threadId"], run["id"], jsWhitespace, outcome, prefix+"provider-stop-reason", prefix+"interrupt-result", run["activeAttemptId"]).Scan(&text, &item, &message, &failure, &notice, &model)
	if err != nil {
		return childReport{}, err
	}
	report := childReport{attributed: item != nil || message != nil, notice: notice != nil}
	if item != nil {
		report.item = *item
	}
	switch {
	case failure != nil:
		report.text = *failure
		if text != nil {
			report.text += "\n\nLast assistant message before the run failed:\n\n" + *text
		}
	case text != nil:
		report.text = *text
	case outcome == "completed":
		report.text = "Child task completed without an assistant result."
	default:
		report.text = "Child task ended with status " + outcome + "."
	}
	if failure == nil && notice != nil {
		report.text += "\n\n" + *notice
	}
	if requested := rawString(asObject(run["modelSelection"]), "model"); model != nil && *model != requested {
		report.text = fmt.Sprintf("Requested model %s; the provider reported running %s.\n\n%s", requested, *model, report.text)
	}
	return report, nil
}

func taskReport(tx *sql.Tx, run object, outcome string) (childReport, error) {
	result, err := reportForRun(tx, run, outcome)
	if err != nil || outcome != "completed" || result.attributed || result.notice {
		return result, err
	}
	// A silent continuation carries the most recent report from this task's consecutive completed runs.
	earlier, err := objects(tx, `WITH earlier AS (
 SELECT run_id,ordinal,coalesce(julianday(completed_at),1e10) finished,payload_json,status FROM orchestration_v2_projection_runs r
 WHERE thread_id=?1 AND run_id<>?2 AND json_extract(payload_json,'$.startedAt') IS NOT NULL AND status<>'rolled_back'
 AND (coalesce(julianday(completed_at),1e10),ordinal)<(coalesce(julianday(?3),1e10),?4)
 AND NOT EXISTS(SELECT 1 FROM orchestration_v2_projection_messages WHERE thread_id=?1 AND run_id=r.run_id AND json_extract(payload_json,'$.notification.source.kind')='monitor' AND json_extract(payload_json,'$.notification.outcome')='updated')
 ), history AS (
 SELECT *,sum(status<>'completed' OR json_extract(payload_json,'$.delegatedTaskId') IS NOT ?5) OVER (ORDER BY finished DESC,ordinal DESC) AS boundaries FROM earlier
 )
 SELECT payload_json FROM history h WHERE boundaries=0 AND (
 EXISTS(SELECT 1 FROM orchestration_v2_projection_messages WHERE thread_id=?1 AND run_id=h.run_id AND role='assistant' AND length(trim(json_extract(payload_json,'$.text'),?6))>0) OR
 EXISTS(SELECT 1 FROM orchestration_v2_projection_turn_items WHERE thread_id=?1 AND run_id=h.run_id AND type='assistant_message' AND length(trim(json_extract(payload_json,'$.text'),?6))>0))
 ORDER BY finished DESC,ordinal DESC LIMIT 1`, run["threadId"], run["id"], run["completedAt"], run["ordinal"], run["delegatedTaskId"], jsWhitespace)
	if err != nil || len(earlier) == 0 {
		return result, err
	}
	return reportForRun(tx, earlier[0], "completed")
}
