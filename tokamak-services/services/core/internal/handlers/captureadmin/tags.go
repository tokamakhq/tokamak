package captureadmin

import "tokamak/core/internal/handlers/usagemeta"

func normalizeTags(in []string) ([]string, int) {
	tags, rejected := usagemeta.NormalizeTags(in)
	if tags == nil {
		tags = []string{}
	}
	return tags, rejected
}
