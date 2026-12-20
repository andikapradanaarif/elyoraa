package usecase

import (
	"path/filepath"
	"text/template"
)

type recoveryTemplate struct {
	t *template.Template
}

func (r recoveryTemplate) Execute(w ioWriter, data any) error {
	return r.t.Execute(w, data)
}

func parseRecoveryTemplate(dir string) (recoveryTemplate, error) {
	t, err := template.ParseFiles(filepath.Join(dir, "review_recovery.md"))
	if err != nil {
		return recoveryTemplate{}, err
	}
	return recoveryTemplate{t: t}, nil
}
