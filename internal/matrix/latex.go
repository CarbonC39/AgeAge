package matrix

import "strings"

// ConvertLatex replaces common inline LaTeX math commands of the form $\cmd$
// with readable Unicode symbols. Arbitrary inline math ($...$) and dollar
// amounts (such as "$100") are left untouched.
func ConvertLatex(s string) string {
	if !strings.Contains(s, `$\`) {
		return s
	}
	var out strings.Builder
	plain := 0
	for i := 0; i < len(s); {
		if s[i] != '`' {
			i++
			continue
		}
		end := i + 1
		for end < len(s) && s[end] == '`' {
			end++
		}
		width := end - i
		lineStart := strings.LastIndexByte(s[:i], '\n') + 1
		fence := width >= 3 && i-lineStart <= 3 && strings.Trim(s[lineStart:i], " ") == ""
		closeAt := end
		matched := false
		for closeAt < len(s) {
			delta := strings.IndexByte(s[closeAt:], '`')
			if delta < 0 {
				closeAt = len(s)
				break
			}
			start := closeAt + delta
			closeAt = start + 1
			for closeAt < len(s) && s[closeAt] == '`' {
				closeAt++
			}
			if !fence && closeAt-start == width {
				matched = true
				break
			}
			if fence && closeAt-start >= width {
				startLine := strings.LastIndexByte(s[:start], '\n') + 1
				rest, _, _ := strings.Cut(s[closeAt:], "\n")
				if startLine > lineStart && start-startLine <= 3 && strings.Trim(s[startLine:start], " ") == "" && strings.TrimSpace(rest) == "" {
					break
				}
			}
		}
		if !fence && !matched {
			i = end
			continue
		}
		out.WriteString(latexReplacer.Replace(s[plain:i]))
		out.WriteString(s[i:closeAt])
		plain, i = closeAt, closeAt
	}
	out.WriteString(latexReplacer.Replace(s[plain:]))
	return out.String()
}

var latexReplacer = strings.NewReplacer(
	// Arrows
	`$\leftrightarrow$`, `↔`,
	`$\Leftrightarrow$`, `⇔`,
	`$\rightarrow$`, `→`,
	`$\leftarrow$`, `←`,
	`$\Rightarrow$`, `⇒`,
	`$\Leftarrow$`, `⇐`,
	`$\uparrow$`, `↑`,
	`$\downarrow$`, `↓`,
	`$\nearrow$`, `↗`,
	`$\searrow$`, `↘`,
	`$\nwarrow$`, `↖`,
	`$\swarrow$`, `↙`,
	`$\mapsto$`, `↦`,
	`$\to$`, `→`,
	`$\gets$`, `←`,

	// Comparison
	`$\approx$`, `≈`,
	`$\simeq$`, `≃`,
	`$\sim$`, `∼`,
	`$\cong$`, `≅`,
	`$\equiv$`, `≡`,
	`$\neq$`, `≠`,
	`$\ne$`, `≠`,
	`$\geq$`, `≥`,
	`$\ge$`, `≥`,
	`$\leq$`, `≤`,
	`$\le$`, `≤`,
	`$\gg$`, `≫`,
	`$\ll$`, `≪`,
	`$\propto$`, `∝`,

	// Arithmetic and calculus
	`$\times$`, `×`,
	`$\div$`, `÷`,
	`$\cdot$`, `·`,
	`$\pm$`, `±`,
	`$\mp$`, `∓`,
	`$\infty$`, `∞`,
	`$\partial$`, `∂`,
	`$\nabla$`, `∇`,
	`$\sqrt{}$`, `√`,
	`$\circ$`, `∘`,
	`$\sum$`, `∑`,
	`$\prod$`, `∏`,
	`$\int$`, `∫`,
	`$\iint$`, `∬`,
	`$\iiint$`, `∭`,

	// Sets and logic
	`$\subseteq$`, `⊆`,
	`$\supseteq$`, `⊇`,
	`$\subset$`, `⊂`,
	`$\supset$`, `⊃`,
	`$\notin$`, `∉`,
	`$\in$`, `∈`,
	`$\cup$`, `∪`,
	`$\cap$`, `∩`,
	`$\emptyset$`, `∅`,
	`$\varnothing$`, `∅`,
	`$\forall$`, `∀`,
	`$\exists$`, `∃`,
	`$\nexists$`, `∄`,
	`$\lnot$`, `¬`,
	`$\neg$`, `¬`,
	`$\wedge$`, `∧`,
	`$\land$`, `∧`,
	`$\vee$`, `∨`,
	`$\lor$`, `∨`,
	`$\oplus$`, `⊕`,
	`$\otimes$`, `⊗`,

	// Greek uppercase
	`$\Gamma$`, `Γ`,
	`$\Delta$`, `Δ`,
	`$\Theta$`, `Θ`,
	`$\Lambda$`, `Λ`,
	`$\Xi$`, `Ξ`,
	`$\Pi$`, `Π`,
	`$\Sigma$`, `Σ`,
	`$\Upsilon$`, `Υ`,
	`$\Phi$`, `Φ`,
	`$\Psi$`, `Ψ`,
	`$\Omega$`, `Ω`,

	// Greek lowercase
	`$\alpha$`, `α`,
	`$\beta$`, `β`,
	`$\gamma$`, `γ`,
	`$\delta$`, `δ`,
	`$\varepsilon$`, `ε`,
	`$\epsilon$`, `ε`,
	`$\zeta$`, `ζ`,
	`$\eta$`, `η`,
	`$\theta$`, `θ`,
	`$\vartheta$`, `θ`,
	`$\iota$`, `ι`,
	`$\kappa$`, `κ`,
	`$\lambda$`, `λ`,
	`$\mu$`, `μ`,
	`$\nu$`, `ν`,
	`$\xi$`, `ξ`,
	`$\pi$`, `π`,
	`$\varpi$`, `ϖ`,
	`$\rho$`, `ρ`,
	`$\varrho$`, `ϱ`,
	`$\sigma$`, `σ`,
	`$\varsigma$`, `ς`,
	`$\tau$`, `τ`,
	`$\upsilon$`, `υ`,
	`$\varphi$`, `φ`,
	`$\phi$`, `φ`,
	`$\chi$`, `χ`,
	`$\psi$`, `ψ`,
	`$\omega$`, `ω`,

	// Misc symbols
	`$\ell$`, `ℓ`,
	`$\hbar$`, `ℏ`,
	`$\Re$`, `ℜ`,
	`$\Im$`, `ℑ`,
	`$\aleph$`, `ℵ`,
	`$\dagger$`, `†`,
	`$\ddagger$`, `‡`,
	`$\star$`, `⋆`,
	`$\bullet$`, `•`,
	`$\cdots$`, `⋯`,
	`$\ldots$`, `…`,
	`$\dots$`, `…`,
	`$\therefore$`, `∴`,
	`$\because$`, `∵`,
	`$\angle$`, `∠`,
	`$\perp$`, `⊥`,
	`$\parallel$`, `∥`,
)
