package challenges

import (
	"fmt"
	"slices"
	"strings"
)

func hasTranslations(c *Challenge) bool {
	s := &c.Spec
	if c.Metadata.TitleI18n != nil || s.SummaryI18n != nil || s.InstructionsI18n != nil || s.Solution.ExplanationI18n != nil {
		return true
	}
	for _, hint := range s.Hints {
		if hint.TitleI18n != nil || hint.TextI18n != nil {
			return true
		}
	}
	for _, check := range s.Checks {
		if check.MessageI18n != nil {
			return true
		}
	}
	return false
}

// Legacy packages have no locale metadata. Preserve their original wording
// under the fallback key even when the source language is unknown.
func mapLegacyText(c *Challenge) error {
	c.Metadata.TitleI18n = LocalizedText{"en": c.Metadata.Title}
	s := &c.Spec
	s.SummaryI18n = LocalizedText{"en": s.Summary}
	s.InstructionsI18n = map[string][]string{"en": slices.Clone(s.Instructions)}
	for i := range s.Hints {
		hint, body, err := c.HintContent(i)
		if err != nil {
			return fmt.Errorf("spec.hints[%d].file: %w", i, err)
		}
		s.Hints[i].TitleI18n = LocalizedText{"en": hint.Title}
		s.Hints[i].TextI18n = LocalizedText{"en": body}
	}
	for i := range s.Checks {
		s.Checks[i].MessageI18n = LocalizedText{"en": s.Checks[i].Message}
	}
	return nil
}

func prepareTranslations(c *Challenge, required []string) error {
	s := &c.Spec
	for _, locale := range required {
		require := func(path string, text LocalizedText) error {
			if strings.TrimSpace(text[locale]) == "" {
				return fmt.Errorf("%s.%s requires non-empty text", path, locale)
			}
			return nil
		}
		if err := require("metadata.titleI18n", c.Metadata.TitleI18n); err != nil {
			return err
		}
		if err := require("spec.summaryI18n", s.SummaryI18n); err != nil {
			return err
		}
		steps := s.InstructionsI18n[locale]
		if len(steps) == 0 {
			return fmt.Errorf("spec.instructionsI18n.%s requires at least one step", locale)
		}
		for i, step := range steps {
			if strings.TrimSpace(step) == "" {
				return fmt.Errorf("spec.instructionsI18n.%s[%d] requires non-empty text", locale, i)
			}
		}
		for i, hint := range s.Hints {
			if err := require(fmt.Sprintf("spec.hints[%d].titleI18n", i), hint.TitleI18n); err != nil {
				return err
			}
			if err := require(fmt.Sprintf("spec.hints[%d].textI18n", i), hint.TextI18n); err != nil {
				return err
			}
		}
		for i, check := range s.Checks {
			if err := require(fmt.Sprintf("spec.checks[%d].messageI18n", i), check.MessageI18n); err != nil {
				return err
			}
		}
		if s.Solution.ExplanationI18n != nil {
			if err := require("spec.solution.explanationI18n", s.Solution.ExplanationI18n); err != nil {
				return err
			}
		}
	}
	c.Metadata.Title = c.Metadata.TitleI18n["en"]
	s.Summary = s.SummaryI18n["en"]
	s.Instructions = slices.Clone(s.InstructionsI18n["en"])
	for i := range s.Hints {
		s.Hints[i].Title = s.Hints[i].TitleI18n["en"]
		s.Hints[i].body = s.Hints[i].TextI18n["en"]
	}
	for i := range s.Checks {
		s.Checks[i].Message = s.Checks[i].MessageI18n["en"]
	}
	return nil
}
