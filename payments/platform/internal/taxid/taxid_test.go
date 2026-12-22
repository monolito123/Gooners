package taxid

import "testing"

func TestCPFAndCNPJ(t *testing.T) {
	for _, s := range []string{"52998224725", "12345678909"} {
		if !CPF(s) || CNPJ(s) || FormatCNPJ(s) != "" {
			t.Errorf("%s is a CPF", s)
		}
	}
	for s, written := range map[string]string{
		"12345678000195": "12.345.678/0001-95",
		"12ABC34501DE35": "12.ABC.345/01DE-35", // the Receita Federal's and Serpro's worked example
		"AA345678000A29": "AA.345.678/000A-29", // the Receita Federal's questions and answers, number 23
		"12345678000A08": "12.345.678/000A-08", // a branch of a company with an earlier number (the same)
		"00000000E08G12": "00.000.000/E08G-12", // the first one given, on 31 July 2026
	} {
		if !CNPJ(s) || CPF(s) || FormatCNPJ(s) != written || Clean(written) != s {
			t.Errorf("%s is a CNPJ, written %q: %q", s, written, FormatCNPJ(s))
		}
	}
	for _, s := range []string{"", "1", "52998224724", "00000000000", "5299822472", "5299822472A", // no CPF
		"12345678000194", "00000000000000", "1234567800019", "123456780001950", "12ABC34501DE36", "12ABC34501DE3A", // no CNPJ
		"12abc34501de35", "12.ABC.345/01DE-35", "12ABC34501D 35", "12ÁBC34501DE3", "12345678000195x"} {
		if CPF(s) || CNPJ(s) || FormatCNPJ(s) != "" {
			t.Errorf("%q passed", s)
		}
	}
	for in, out := range map[string]string{" 12.abc.345/01de-35 ": "12ABC34501DE35", "529.982.247-25": "52998224725", "12345678000195x": "12345678000195X", "": ""} {
		if Clean(in) != out {
			t.Errorf("Clean(%q) = %q", in, Clean(in))
		}
	}
}
