// Package service - update.go 软件更新检查。
//
// 策略：Gitee Releases API 优先（国内访问快），失败回退 GitHub Releases API。
// 只比较正式发布（GitHub latest 端点天然排除 draft/prerelease；
// Gitee latest 取最新已发布版本）。
package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// 仓库地址（与 README 保持一致）
const (
	repoOwner = "suoten"
	repoName  = "dbbridge"

	giteeLatestURL  = "https://gitee.com/api/v5/repos/" + repoOwner + "/" + repoName + "/releases/latest"
	githubLatestURL = "https://api.github.com/repos/" + repoOwner + "/" + repoName + "/releases/latest"
)

// UpdateCheckResult 更新检查结果
type UpdateCheckResult struct {
	HasUpdate      bool   `json:"hasUpdate"`                // 是否有新版本
	LatestVersion  string `json:"latestVersion,omitempty"`  // 最新版本（如 "2.2.0"）
	CurrentVersion string `json:"currentVersion"`           // 当前版本
	DownloadURL    string `json:"downloadUrl,omitempty"`    // 下载页（Releases 地址）
	Source         string `json:"source,omitempty"`         // 版本信息来源："gitee" / "github"
	Error          string `json:"error,omitempty"`          // 检查失败原因（不影响使用，仅展示）
}

// releaseAPI 响应中需要的字段
type releaseResp struct {
	TagName string `json:"tag_name"`
	HTMLURL string `json:"html_url"`
}

// CheckUpdate 检查更新：对比最新 Release 与当前版本。
// 网络失败/超时不会报错打断使用，返回 Error 字段说明即可。
// 开发模式（"dev"/空版本）跳过检查：dev 恒小于任何正式版，提示更新没有意义。
func CheckUpdate(currentVersion string) UpdateCheckResult {
	result := UpdateCheckResult{CurrentVersion: currentVersion}
	if currentVersion == "dev" || currentVersion == "" {
		result.Error = "开发模式不检查更新"
		return result
	}

	latest, htmlURL, source, err := fetchLatestRelease()
	if err != nil {
		result.Error = "检查更新失败: " + err.Error()
		return result
	}
	result.LatestVersion = latest
	result.DownloadURL = htmlURL
	result.Source = source
	result.HasUpdate = compareSemver(latest, currentVersion) > 0
	return result
}

// fetchLatestRelease 依次尝试 Gitee、GitHub，取首个成功响应
func fetchLatestRelease() (version, htmlURL, source string, err error) {
	endpoints := []struct {
		name string
		url  string
	}{
		{"gitee", giteeLatestURL},
		{"github", githubLatestURL},
	}
	var lastErr error
	for _, ep := range endpoints {
		rel, e := fetchReleaseJSON(ep.url)
		if e == nil {
			v := normalizeVersion(rel.TagName)
			if v == "" {
				lastErr = fmt.Errorf("%s 返回了无法识别的版本号 %q", ep.name, rel.TagName)
				continue
			}
			url := rel.HTMLURL
			if url == "" {
				// Gitee latest API 不返回 html_url，按 tag 构造直达页；
				// 构造失败兜底到 Releases 列表页
				if rel.TagName != "" {
					url = "https://" + ep.name + ".com/" + repoOwner + "/" + repoName + "/releases/tag/" + rel.TagName
				} else {
					url = "https://" + ep.name + ".com/" + repoOwner + "/" + repoName + "/releases"
				}
			}
			return v, url, ep.name, nil
		}
		lastErr = e
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("无可用更新源")
	}
	return "", "", "", lastErr
}

// fetchReleaseJSON 请求单个 Release API（5 秒超时，不重试）
func fetchReleaseJSON(url string) (*releaseResp, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	// GitHub API 要求 UA；Gitee 对 UA 不敏感但带上无妨
	req.Header.Set("User-Agent", "DBBridge-UpdateChecker")
	req.Header.Set("Accept", "application/json")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	var rel releaseResp
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return nil, err
	}
	return &rel, nil
}

// normalizeVersion 去掉 tag 的 v/V 前缀与预发布后缀（"v2.1.0-beta1" -> "2.1.0"），非法返回空
func normalizeVersion(tag string) string {
	v := strings.TrimSpace(tag)
	v = strings.TrimPrefix(strings.TrimPrefix(v, "v"), "V")
	// 预发布后缀整体截断（"2.1.0-beta1" -> "2.1.0"）
	v = strings.SplitN(v, "-", 2)[0]
	if v == "" {
		return ""
	}
	for _, part := range strings.Split(v, ".") {
		if _, err := strconv.Atoi(part); err != nil {
			return ""
		}
	}
	return v
}

// compareSemver 语义化版本比较：a > b 返回 1，a < b 返回 -1，相等返回 0。
// 段数不一致时短版本补 0（2.1 vs 2.1.0 相等）；非数字段按 0 处理。
func compareSemver(a, b string) int {
	as := semverParts(a)
	bs := semverParts(b)
	n := len(as)
	if len(bs) > n {
		n = len(bs)
	}
	for i := 0; i < n; i++ {
		var ai, bi int
		if i < len(as) {
			ai = as[i]
		}
		if i < len(bs) {
			bi = bs[i]
		}
		if ai != bi {
			if ai > bi {
				return 1
			}
			return -1
		}
	}
	return 0
}

func semverParts(v string) []int {
	v = strings.SplitN(strings.TrimSpace(v), "-", 2)[0] // 去预发布后缀
	parts := strings.Split(v, ".")
	nums := make([]int, 0, len(parts))
	for _, p := range parts {
		n, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil {
			nums = append(nums, 0)
			continue
		}
		nums = append(nums, n)
	}
	return nums
}
