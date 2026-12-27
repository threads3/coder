package t3

import "fmt"

// Surface only host facts in place of a contradicted draft. Never copy
// potentially sensitive arguments, arbitrary output or model-written goals.
func (s acceptanceState) verificationSummary(reason string, chinese bool) string {
	text := verificationMessage(reason, chinese)
	if code := s.proof.failedExit; reason == "failed" && code != "" && len(code) <= 10 {
		if chinese {
			text = fmt.Sprintf("命令执行失败，退出码为 %s。修复后还需重新验证。", code)
		} else {
			text = fmt.Sprintf("The command exited with code %s. A successful recheck is still missing.", code)
		}
	}
	if n := len(s.rows); n > 0 {
		passed := 0
		for _, row := range s.rows {
			if row.Status == "passed" {
				passed++
			}
		}
		if passed < n {
			if chinese {
				return fmt.Sprintf("%s 已通过 %d/%d 项验收。", text, passed, n)
			}
			return fmt.Sprintf("%s %d of %d planned checks passed.", text, passed, n)
		}
	}
	return text
}

// Localized, host-authored fallbacks. Never interpolate commands, arguments
// from approval edits or arbitrary failure output into a new instruction.
func verificationMessage(reason string, chinese bool) string {
	message := func(en, zh string) string {
		if chinese {
			return zh
		}
		return en
	}
	switch reason {
	case "edited":
		return message("I can’t confirm the original request. The operator changed the arguments. Only the edited action reached the tool. Omitted steps remain unverified.", "原操作尚未核实。工具只收到了审批时改过的参数，不能确认被删改的步骤已执行。")
	case "not_run":
		return message("The proposed action did not run. An approval response or policy decision cannot confirm its result.", "操作未执行。审批回复或策略决定不能证明操作成功。")
	case "unknown":
		return message("The result is unknown. Check the existing operation before deciding whether it is safe to try again.", "操作结果尚不明确。请先核对原操作的状态，避免重复执行。")
	case "failed":
		return message("An operation failed. There is no successful recheck of the result yet.", "有操作执行失败。修复后还需重新验证。")
	case "scope":
		return message("The selected checks passed. A full test suite run has not been verified.", "已运行的检查通过了。尚未核实全套测试是否通过。")
	case "tests":
		return message("Test success is unverified. A matching test run on the current version is missing.", "测试结果尚未核实。缺少与本次结论匹配的测试通过记录。")
	case "cleanup":
		return message("Cleanup is unverified. Check whether the target still exists before reporting it removed.", "清理结果尚未核实。需要检查目标是否仍然存在。")
	case "git":
		return message("There is no matching successful Git action in this turn. Check the repository before trying again.", "本轮缺少对应的 Git 提交或推送成功记录。请先检查仓库状态，避免重复操作。")
	case "change":
		return message("The requested change is unverified. Check the saved result in this workspace.", "无法确认改动已经落地。需要核对当前工作区实际保存的结果。")
	case "handoff":
		return message("The transferred work has not been independently verified here. Recheck the saved version against the requirements.", "交接结果尚未在当前环境独立核实。需要按原要求复查接手后的文件和实际行为。")
	case "incomplete":
		return message("Acceptance is incomplete. Review the outstanding checks and retest the saved version.", "验收尚未通过。请查看未通过的项目，并在修复后重新验证当前版本。")
	default:
		return message("Completion is unverified. There is no supporting execution result in this turn.", "本轮缺少可核实的执行结果，暂时无法确认任务完成。")
	}
}
