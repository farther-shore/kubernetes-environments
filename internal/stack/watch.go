package stack

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
)

// Affected reports whether a change to files means a new deployment of the
// service. A service without watch paths is affected by every change.
func Affected(svc v1alpha1.Service, files []string) bool {
	if len(svc.WatchPaths) == 0 {
		return true
	}
	patterns := make([]watchPath, 0, len(svc.WatchPaths))
	for _, text := range svc.WatchPaths {
		pattern, err := parseWatchPath(text)
		if err != nil {
			return true // Validate refuses these; deploying too much is the safe side
		}
		patterns = append(patterns, pattern)
	}
	for _, file := range files {
		// As in a .gitignore file, the last pattern that matches decides.
		matched := false
		for _, pattern := range patterns {
			if pattern.files.MatchString(file) {
				matched = !pattern.negated
			}
		}
		if matched {
			return true
		}
	}
	return false
}

type watchPath struct {
	negated bool
	files   *regexp.Regexp
}

func checkWatchPath(text string) error {
	_, err := parseWatchPath(text)
	return err
}

// parseWatchPath turns one gitignore pattern into an expression that matches
// the files it covers, those under a directory it names included.
func parseWatchPath(text string) (watchPath, error) {
	pattern, negated := strings.CutPrefix(text, "!")
	pattern, directory := strings.CutSuffix(pattern, "/")
	if strings.Trim(pattern, "/ ") == "" {
		return watchPath{}, errors.New("a watch path must name something, such as apps/api/**")
	}
	// A pattern with a slash before its end starts at the top of the
	// repository; any other matches at every depth.
	expr := "^(?:.*/)?"
	if strings.Contains(pattern, "/") {
		expr, pattern = "^", strings.TrimPrefix(pattern, "/")
	}
	segments := strings.Split(pattern, "/")
	for i, segment := range segments {
		last := i == len(segments)-1
		if segment == "**" {
			if last {
				expr += ".+"
			} else {
				expr += "(?:.*/)?"
			}
			continue
		}
		part, err := segmentExpr(segment)
		if err != nil {
			return watchPath{}, fmt.Errorf("%q is not a valid pattern: %w", text, err)
		}
		expr += part
		if !last {
			expr += "/"
		}
	}
	if directory {
		expr += "/.*$"
	} else {
		expr += "(?:/.*)?$"
	}
	files, err := regexp.Compile(expr)
	if err != nil {
		return watchPath{}, fmt.Errorf("%q is not a valid pattern", text)
	}
	return watchPath{negated: negated, files: files}, nil
}

// segmentExpr translates the part of a pattern between two slashes.
func segmentExpr(segment string) (string, error) {
	var expr strings.Builder
	runes := []rune(segment)
	for i := 0; i < len(runes); i++ {
		switch c := runes[i]; c {
		case '*':
			expr.WriteString("[^/]*")
		case '?':
			expr.WriteString("[^/]")
		case '\\':
			if i++; i == len(runes) {
				return "", errors.New("it ends with a backslash")
			}
			expr.WriteString(regexp.QuoteMeta(string(runes[i])))
		case '[':
			end := i + 1
			if end < len(runes) && (runes[end] == '!' || runes[end] == '^') {
				end++
			}
			for end++; end < len(runes) && runes[end] != ']'; end++ {
			}
			if end >= len(runes) {
				return "", errors.New("a [ has no matching ]")
			}
			class := string(runes[i+1 : end])
			if rest, not := strings.CutPrefix(class, "!"); not {
				class = "^" + rest
			}
			expr.WriteString("[" + strings.NewReplacer("[", `\[`, "&&", `&\&`).Replace(class) + "]")
			i = end
		default:
			expr.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	return expr.String(), nil
}
