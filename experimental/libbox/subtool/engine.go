package subtool

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/iancoleman/orderedmap"
)

// TemplateLogicControlConfiguration 定义了模板中 `_extra` 字段的结构
type TemplateLogicControlConfiguration struct {
	RemoteSubscriptionUrls [][]string `json:"sub_urls"`
	NodeFilterRegexPattern string     `json:"filter_keywords"`
	RegionalGroupConfigs   [][]string `json:"regions"`
}

type ScheduledSubscriptionFetchTask struct {
	SubscriptionLabel string
	SubscriptionUrl   string
}

// ProcessTemplateString 接收模板 JSON 字符串，执行拉取、过滤、分组、替换，返回最终 JSON 字符串
func ProcessTemplateString(templateContent string) (string, error) {
	if strings.TrimSpace(templateContent) == "" {
		return "", fmt.Errorf("模板内容为空")
	}

	targetMap := orderedmap.New()
	if err := json.Unmarshal([]byte(templateContent), &targetMap); err != nil {
		return "", fmt.Errorf("模板 JSON 解析失败: %w", err)
	}

	// 提取 _extra 控制逻辑
	var controlConfig TemplateLogicControlConfiguration
	if extraNode, exists := targetMap.Get("_extra"); exists {
		jsonBytes, _ := json.Marshal(extraNode)
		if err := json.Unmarshal(jsonBytes, &controlConfig); err != nil {
			return "", fmt.Errorf("解析 _extra 控制配置失败: %w", err)
		}
	} else {
		return "", fmt.Errorf("模板中未找到 _extra 控制字段")
	}

	// 提取订阅源任务
	var fetchTasks []ScheduledSubscriptionFetchTask
	for _, urlPair := range controlConfig.RemoteSubscriptionUrls {
		if len(urlPair) >= 2 {
			fetchTasks = append(fetchTasks, ScheduledSubscriptionFetchTask{
				SubscriptionLabel: urlPair[0],
				SubscriptionUrl:   urlPair[1],
			})
		}
	}

	if len(fetchTasks) == 0 {
		return "", fmt.Errorf("未在 _extra 中指定任何有效的订阅源 (sub_urls)")
	}

	// 抓取并解析节点，订阅请求最多等待 30 秒。
	nodes, err := fetchAndConvertProxies(fetchTasks, controlConfig)
	if err != nil {
		return "", err
	}
	if len(nodes) == 0 {
		return "", fmt.Errorf("从所有订阅源中均未获取到有效节点")
	}

	// 注入并组装
	finalMap := injectNodesAndGroups(targetMap, controlConfig, nodes)

	var outputBuffer bytes.Buffer
	jsonEncoder := json.NewEncoder(&outputBuffer)
	jsonEncoder.SetEscapeHTML(false)
	jsonEncoder.SetIndent("", "  ")
	if err := jsonEncoder.Encode(finalMap); err != nil {
		return "", fmt.Errorf("生成最终 JSON 失败: %w", err)
	}

	return outputBuffer.String(), nil
}

func fetchAndConvertProxies(
	fetchTasks []ScheduledSubscriptionFetchTask,
	controlConfig TemplateLogicControlConfiguration,
) ([]StandardSingBoxOutboundConfiguration, error) {

	finalNodes := []StandardSingBoxOutboundConfiguration{}
	registry := make(map[string]bool)

	var filterRegex *regexp.Regexp
	if controlConfig.NodeFilterRegexPattern != "" {
		var err error
		filterRegex, err = regexp.Compile("(?i)" + controlConfig.NodeFilterRegexPattern)
		if err != nil {
			return nil, fmt.Errorf("过滤正则表达式语法错误: %w", err)
		}
	}

	// 与独立 sub-tools 保持一致：订阅请求超时为 30 秒。
	httpClient := &http.Client{
		Timeout:   30 * time.Second,
		Transport: subscriptionTransport(),
	}
	if httpClient.Transport != nil {
		defer httpClient.CloseIdleConnections()
	}

	var fetchErrors []string

	for _, task := range fetchTasks {
		rawContent, err := downloadRawSubscriptionContentWithTimeout(httpClient, task.SubscriptionUrl)
		if err != nil {
			fetchErrors = append(fetchErrors, fmt.Sprintf("[%s] 请求失败: %v", task.SubscriptionLabel, err))
			continue
		}

		decodedContent, decErr := AttemptRobustBase64DecodingOfSubscriptionContent(rawContent)
		if decErr != nil {
			decodedContent = rawContent
		}

		lines := strings.Split(decodedContent, "\n")
		for _, line := range lines {
			sanitized := strings.TrimSpace(line)
			if sanitized == "" {
				continue
			}

			node, convErr := ConvertRawSubscriptionProtocolUriIntoStandardSingBoxOutbound(sanitized)
			if convErr != nil || node == nil {
				continue
			}

			if filterRegex != nil && filterRegex.MatchString(node.Tag) {
				continue
			}

			fingerprint := fmt.Sprintf("%s:%d:%s", node.ServerAddress, node.ServerPort, node.Tag)
			if registry[fingerprint] {
				continue
			}

			finalNodes = append(finalNodes, *node)
			registry[fingerprint] = true
		}
	}

	// 如果所有源均拉取失败，返回具体错误汇总
	if len(finalNodes) == 0 && len(fetchErrors) > 0 {
		return nil, fmt.Errorf("所有订阅抓取失败:\n%s", strings.Join(fetchErrors, "\n"))
	}

	return finalNodes, nil
}

// downloadRawSubscriptionContentWithTimeout 下载订阅正文，限制响应大小并避免错误提示泄露订阅令牌。
func downloadRawSubscriptionContentWithTimeout(subscriptionHttpClient *http.Client, subscriptionUrl string) (string, error) {
	subscriptionRequest, requestCreationError := http.NewRequest(http.MethodGet, subscriptionUrl, nil)
	if requestCreationError != nil {
		return "", fmt.Errorf("订阅地址格式无效")
	}
	// 与独立 sub-tools 使用相同的 User-Agent，避免订阅服务返回完整配置而非分享链接。
	subscriptionRequest.Header.Set("User-Agent", "Go-http-client/1.1")
	subscriptionResponse, requestError := subscriptionHttpClient.Do(subscriptionRequest)
	if requestError != nil {
		return "", subscriptionRequestError(requestError)
	}
	defer subscriptionResponse.Body.Close()
	if subscriptionResponse.StatusCode < 200 || subscriptionResponse.StatusCode >= 300 {
		return "", fmt.Errorf("订阅服务器返回 HTTP %d", subscriptionResponse.StatusCode)
	}
	const maximumSubscriptionResponseBodySizeInBytes = 16 << 20
	responseBodyBytes, responseReadError := io.ReadAll(io.LimitReader(subscriptionResponse.Body, maximumSubscriptionResponseBodySizeInBytes+1))
	if responseReadError != nil {
		return "", fmt.Errorf("订阅正文读取失败")
	}
	if len(responseBodyBytes) > maximumSubscriptionResponseBodySizeInBytes {
		return "", fmt.Errorf("订阅正文超过 16 MiB 限制")
	}
	subscriptionContent := strings.TrimSpace(strings.TrimPrefix(string(responseBodyBytes), "\ufeff"))
	if subscriptionContent == "" {
		return "", fmt.Errorf("订阅正文为空")
	}
	return subscriptionContent, nil
}

func injectNodesAndGroups(
	templateMap *orderedmap.OrderedMap,
	controlConfig TemplateLogicControlConfiguration,
	availableNodes []StandardSingBoxOutboundConfiguration,
) *orderedmap.OrderedMap {
	templateMap.Delete("_extra")
	raw, _ := templateMap.Get("outbounds")
	outbounds, ok := raw.([]interface{})
	if !ok {
		return templateMap
	}

	allTags := make([]string, 0, len(availableNodes))
	for _, node := range availableNodes {
		allTags = append(allTags, node.Tag)
	}

	// regions: [组名, 正则, 可选占位符短名]。组名本身也可用于占位符。
	regionTags := make(map[string][]string)
	placeholders := make(map[string][]string)
	var labels []string
	matched := make(map[string]bool)
	for _, rule := range controlConfig.RegionalGroupConfigs {
		if len(rule) < 2 || rule[0] == "" {
			continue
		}
		label := rule[0]
		if _, exists := regionTags[label]; exists {
			continue
		}
		pattern, err := regexp.Compile("(?i)" + rule[1])
		if err != nil {
			continue
		}
		var matches []string
		for _, tag := range allTags {
			if pattern.MatchString(tag) {
				matches = append(matches, tag)
				matched[tag] = true
			}
		}
		labels = append(labels, label)
		regionTags[label] = matches
		placeholders["<"+strings.ToLower(label)+"-proxies>"] = matches
		if len(rule) > 2 && rule[2] != "" {
			placeholders["<"+strings.ToLower(rule[2])+"-proxies>"] = matches
		}
	}

	// 按订阅顺序取所有地区的补集，仅提供节点，不生成地区组。
	var otherTags []string
	for _, tag := range allTags {
		if !matched[tag] {
			otherTags = append(otherTags, tag)
		}
	}
	placeholders["<other-proxies>"] = otherTags

	// 先收集手动组，使覆盖行为与动态占位符的位置无关。
	manual := make(map[string]bool)
	for _, item := range outbounds {
		if group, ok := item.(orderedmap.OrderedMap); ok {
			tag, _ := group.Get("tag")
			if label, ok := tag.(string); ok {
				manual[label] = true
			}
		}
	}

	hidden := make(map[string]bool)
	var dynamic []interface{}
	var groupTags []string
	for _, label := range labels {
		tags := regionTags[label]
		if len(tags) == 0 {
			if !manual[label] {
				hidden[label] = true
			}
			continue
		}
		groupTags = append(groupTags, label)
		if !manual[label] {
			dynamic = append(dynamic, StandardSingBoxOutboundConfiguration{
				Type:                "urltest",
				Tag:                 label,
				Outbounds:           tags,
				ConnectivityTestUrl: "https://www.gstatic.com/generate_204",
				TestInterval:        "3m",
				ToleranceValue:      150,
			})
		}
	}
	placeholders["<all-proxies>"] = allTags
	placeholders["<all-region-groups>"] = groupTags

	var result []interface{}
	for _, item := range outbounds {
		if item == "<dynamic-region-groups>" {
			result = append(result, dynamic...)
			continue
		}
		group, ok := item.(orderedmap.OrderedMap)
		if !ok {
			result = append(result, item)
			continue
		}
		// 手动出站只展开显式占位符，不补字段。
		rawMembers, _ := group.Get("outbounds")
		if members, ok := rawMembers.([]interface{}); ok {
			expanded := make([]interface{}, 0, len(members))
			for _, member := range members {
				name, isString := member.(string)
				if tags, found := placeholders[strings.ToLower(name)]; isString && found {
					for _, tag := range tags {
						expanded = append(expanded, tag)
					}
				} else {
					expanded = append(expanded, member)
				}
			}
			group.Set("outbounds", expanded)
		}
		result = append(result, group)
	}
	result = pruneEmptyGroups(result, hidden)
	for _, node := range availableNodes {
		result = append(result, node)
	}
	templateMap.Set("outbounds", result)
	return templateMap
}

// 删除空组后，引用它的上层组也可能变空，逐轮处理直到没有新增隐藏组。
func pruneEmptyGroups(items []interface{}, hidden map[string]bool) []interface{} {
	for {
		before := len(hidden)
		kept := items[:0]
		for _, item := range items {
			group, ok := item.(orderedmap.OrderedMap)
			if !ok {
				kept = append(kept, item)
				continue
			}
			raw, _ := group.Get("outbounds")
			members, hasList := raw.([]interface{})
			if hasList {
				filtered := members[:0]
				for _, member := range members {
					if tag, ok := member.(string); ok && hidden[tag] {
						continue
					}
					filtered = append(filtered, member)
				}
				group.Set("outbounds", filtered)
				members = filtered
			}
			value, _ := group.Get("default")
			if tag, ok := value.(string); ok && hidden[tag] {
				group.Delete("default")
			}
			hide, _ := group.Get("_hide_if_empty")
			if hide == true && len(members) == 0 {
				value, _ := group.Get("tag")
				if tag, ok := value.(string); ok {
					hidden[tag] = true
				}
				continue
			}
			kept = append(kept, group)
		}
		items = kept
		if len(hidden) == before {
			break
		}
	}
	for i, item := range items {
		if group, ok := item.(orderedmap.OrderedMap); ok {
			group.Delete("_hide_if_empty")
			items[i] = group
		}
	}
	return items
}
