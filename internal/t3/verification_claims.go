package t3

import (
	"regexp"
	"strings"

	"github.com/threads3/coder/internal/claims"
)

// Wording can request evidence, never supply it. Checklist and handoff
// decisions do not depend on recognizing the language of the answer.
type completionClaims struct {
	tests, cleanup, write, complete, verified bool
	commit, push, allTests                    bool
	files                                     []string
	runners                                   []string
}

func (c completionClaims) any() bool {
	return c.tests || c.cleanup || c.write || c.complete || c.verified || c.commit || c.push
}

// Match locally. "Tests passed with no failures" is an affirmative claim,
// "I can't say the tests passed" and a quoted transcript are not.
var (
	claimParts = regexp.MustCompile(`(?i)[。！？!?；;,，]|[.]\s+|\b(?:but|however)\b|但是|不过`)
	nonClaim   = regexp.MustCompile(`(?i)\b(?:never|not|no|without|missing|lack(?:s|ing)?|cannot|can['’]t|didn['’]t|unable|before|whether|if|unless|would|could|should|will|must|may|might|expected?|planned?|reported|claims?|claimed|says?|example|previously)\b` +
		`|未|没有|缺少|缺乏|尚无|找不到|无法|不能|不可|并非|如果|是否|待确认|需要|计划|将会|据称|声称|原先|上次|之前|此前|并不|不代表|不表示|尚不|不确定|不能确认|示例`)
	testPassClaim = regexp.MustCompile(`(?i)\b(?:tests?|test suite|pytest|unittest|go test)\s+(?:(?:has|have|is|are|was|were|all|now|successfully)\s+){0,3}(?:pass(?:es|ed|ing)?|succeeded|successful|green|ok)\b` +
		`|(?:测试|单测|用例|pytest|go test|unittest)(?:套件|结果|[共计一]|\s|\d|[项个条]|均|已|全[部数]?|都|顺利|成功|[:：/]){0,16}(?:通过|成功|全绿)` +
		`|(?:全部|均|都|已)通过(?:了)?(?:所有|全部)?(?:测试|单测|用例)`)
	wholeSuiteClaim = regexp.MustCompile(`(?i)\b(?:all (?:the )?(?:(?:unit|integration) )?tests|(?:full|entire|whole) test suite)\b` +
		`|(?:全量|全部|所有|全套)(?:单元测试|测试|单测|用例)|^(?:单元测试|测试|单测|用例)(?:已)?全[部数]通过`)
	verifiedClaim = regexp.MustCompile(`(?i)\b(?:checks?|validation|verification)\s+(?:(?:has|have|is|are|was|were|all|now|successfully)\s+){0,3}(?:pass(?:es|ed|ing)?|succeeded|successful|green|ok)\b` +
		`|\bpassed\s+(?:all\s+)?(?:\d+\s+)?checks?\b|(?:验收|检查|校验|验证|核验|复验|复查)(?:\s|[项个条]|\d|已|均|全[部数]?|都|顺利|[:：/]){0,12}(?:通过|成功|完成|全绿)` +
		`|(?:已|全部)通过(?:了)?(?:所有|全部)?(?:验收|检查|验证|复验)|已(?:经)?(?:核实|验证完毕)`)
	cleanupClaim = regexp.MustCompile(`(?i)\b(?:removed|deleted|cleared|cleaned up)\b|已(?:经)?(?:删除|移除|清理|清除|清空|删掉)` +
		`|(?:清理|清除|删除|删掉|移除|清空)(?:了|成功|完成|完毕|干净)|(?:缓存|临时文件)(?:均已?|都已?|已)?(?:不存在|清理|删除)`)
	// Removing an import or a condition is a code change. Reserve an
	// absence check for filesystem cleanup and cache removals.
	codeRemoval = regexp.MustCompile(`(?i)\b(?:imports?|branches?|conditions?|parameters?|options?|comments?|functions?|methods?|lines?|fields?|codes?|logic|dependencies|buttons?|handlers?)\b|导入|逻辑|判断|分支|参数|条件|注释|函数|方法|代码|依赖|字段|按钮`)
	fileRemoval = regexp.MustCompile(`(?i)\b(?:cache|files?|directories|directory|folders?)\b|__pycache__|缓存|文件|目录`)
	definition  = regexp.MustCompile(`(?i)["”’」』]\s*(?:表示|指的是|意味着|是指|means?\b|refers to\b)`)
	writeClaim  = regexp.MustCompile(`(?i)\b(?:created|wrote|written|saved|generated|updated|modified|fixed|repaired|implemented)\s+(?:(?:a|an|the|new|your)\s+){0,3}(?:\S+\.[a-z0-9]{1,10}\b|files?\b|report\b|patch\b|bug\b|issue\b|code\b)` +
		`|\b(?:file|patch|report|bug|issue)\s+(?:(?:is|has|been|was)\s+){1,3}(?:saved|written|created|updated|fixed)\b` +
		`|已(?:经)?(?:成功)?(?:写入|创建|保存|生成|修复|修好|改好|改动|修改|更新|实现)|(?:写入|创建|生成|修复|保存|更新)(?:成功|完成|了文件)`)
	// Only attribute an explicit object next to a writing verb. A patch
	// description may name other files that were only read.
	namedWrite  = regexp.MustCompile(`(?i)(?:\b(?:created|wrote|written|saved|generated|updated|modified)\s+(?:(?:a|an|the|new|your|file)\s+){0,3}|已(?:经)?(?:成功)?(?:写入|创建|保存|生成|修改|更新)(?:文件|了|到|为|\s|[:：]){0,8})["'“]?([\pL\pN_./~-]+\.[a-z0-9]{1,12})\b`)
	commitClaim = regexp.MustCompile(`(?i)\bcommitted\b|已(?:经)?(?:成功)?提交|提交(?:成功|完成|了代码)`)
	pushClaim   = regexp.MustCompile(`(?i)\bpushed\b|已(?:经)?(?:成功)?推送|推送(?:成功|完成|了代码)`)
	doneClaim   = regexp.MustCompile(`(?i)^(?:(?:all\s+)?(?:done|complete|completed|finished|success|fixed|verified)|all\s+set)[.! ]*$` +
		`|\b(?:task|work|job|update|command|request|everything|operation|implementation|cleanup|all steps)\s+(?:(?:is|has|been|was|now|successfully)\s+){0,4}(?:done|completed?|finished|succeeded|successful|verified|ready)\b` +
		`|\b(?:i|we)(?:['’]ve| have)? (?:successfully )?(?:finished|completed|verified)\b|^(?:finished|completed|verified)\s+(?:the|this|your)\b` +
		`|已(?:经)?(?:全部|成功|顺利)?(?:完成|搞定|处理好|处理完|解决|执行成功)|(?:操作|执行|任务|工作|修改|修复|处理|交接|交付|命令)(?:已|全部|均|顺利)?(?:成功|完成|完毕)|^(?:(?:全部)?(?:完成了?|搞定了?|改好了?|修好了?|处理完毕)|全部通过)$`)
	claimMarkup = strings.NewReplacer("*", "", "`", "", "~", "")
)

func affirmative(re *regexp.Regexp, part string) bool {
	match := re.FindStringIndex(part)
	return match != nil && !nonClaim.MatchString(part[:match[0]]) && claims.AffirmativeContext(part[:match[0]])
}

func (c *completionClaims) readPart(part string) {
	part = strings.TrimSpace(part)
	if part == "" || strings.HasSuffix(part, "吗") || strings.HasSuffix(part, "么") || definition.MatchString(part) {
		return
	}
	// Use the audit's runner attribution and avoid mistaking a directory
	// named "tests" in a compilation command for an executed test suite.
	testPart := part
	if strings.Contains(part, "compile") {
		testPart = claims.MaskCompilationTestTargets(part)
	}
	pass := affirmative(testPassClaim, testPart)
	if pass || !nonClaim.MatchString(testPart) {
		runners := claims.TestClaimRunners(testPart)
		if pass && len(runners) == 0 {
			// A Chinese predicate may follow an English command name.
			match := strings.ToLower(testPassClaim.FindString(testPart))
			switch {
			case strings.HasPrefix(match, "go test"):
				runners = []string{"go"}
			case strings.HasPrefix(match, "pytest"):
				runners = []string{"pytest"}
			case strings.HasPrefix(match, "unittest"):
				runners = []string{"unittest"}
			}
		}
		c.runners = append(c.runners, runners...)
		c.tests = c.tests || len(runners) > 0 || pass
		if pass || len(runners) > 0 {
			c.allTests = c.allTests || wholeSuiteClaim.MatchString(testPart)
		}
	}
	c.verified = c.verified || affirmative(verifiedClaim, part)
	if affirmative(cleanupClaim, part) {
		if codeRemoval.MatchString(part) && !fileRemoval.MatchString(part) {
			c.write = true
		} else {
			c.cleanup = true
		}
	}
	if affirmative(writeClaim, part) {
		c.write = true
		if m := namedWrite.FindStringSubmatch(part); m != nil {
			c.files = append(c.files, m[1])
		}
	}
	c.commit = c.commit || affirmative(commitClaim, part)
	c.push = c.push || affirmative(pushClaim, part)
	c.complete = c.complete || affirmative(doneClaim, part)
}

func claimsIn(text string) completionClaims {
	out, _ := scanClaims(text, false)
	return out
}

func scanClaims(text string, inCode bool) (completionClaims, bool) {
	var out completionClaims
	for line := range strings.SplitSeq(text, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~") {
			inCode = !inCode
			continue
		}
		if inCode || strings.HasPrefix(line, ">") {
			continue
		}
		line = strings.ReplaceAll(claimMarkup.Replace(line), "go test ./...", "go test")
		start := 0
		for _, end := range claimParts.FindAllStringIndex(line, -1) {
			if sep := line[end[0]:end[1]]; sep != "?" && sep != "？" {
				out.readPart(line[start:end[0]])
			}
			start = end[1]
		}
		out.readPart(line[start:])
	}
	return out, inCode
}
