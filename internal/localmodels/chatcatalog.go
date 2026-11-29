package localmodels

// ChatEntry is a chat model the app can download: one GGUF file on Hugging Face, pinned by its commit and the
// sha256 of its LFS object, under a free licence (Apache-2.0 or MIT; models under custom licences, such as
// Llama's or the older Gemma terms, are left out, and anyone can still add their own file).
type ChatEntry struct {
	ID       string  // the alias part: local/<ID>
	Label    string  // "Qwen3.5 4B"
	Family   string  // Qwen, Gemma, Phi, SmolLM, Granite
	ParamsB  float64 // billions of parameters
	Quant    string
	Repo     string
	Revision string // the commit the file is pinned to
	RepoFile string
	SHA256   string
	Size     int64
	Licence  string // SPDX id
	LicenceURL,
	Note string // what it is good for
	Ctx   int      // context to run it with (tokens)
	Tools bool     // its chat template handles tools (llama-server --jinja): tool mode native
	Args  []string // extra llama-server flags
	Roles []string // the app's model roles it suits: chat, small, offline, decider (jev), admin (phi)
}

const (
	apache = "https://www.apache.org/licenses/LICENSE-2.0"
	mit    = "https://opensource.org/license/mit"
)

// ChatCatalog is the curated list, smallest first: mostly small language models (0.8-4B) that run on any
// recent CPU, and a few 8B ones for a 6-8 GB GPU. Checked on Hugging Face 2026-11-29.
var ChatCatalog = []ChatEntry{
	{ID: "qwen3.5-0.8b", Label: "Qwen3.5 0.8B", Family: "Qwen", ParamsB: 0.8, Quant: "Q8_0",
		Repo: "unsloth/Qwen3.5-0.8B-GGUF", Revision: "6ab461498e2023f6e3c1baea90a8f0fe38ab64d0", RepoFile: "Qwen3.5-0.8B-Q8_0.gguf",
		SHA256: "0ad885ffd4bb022fc4f0d33a3308fa108ef8613159d3b3a67e23abca056b7a6c", Size: 811843840,
		Licence: "Apache-2.0", LicenceURL: apache, Ctx: 16384, Tools: true, Args: []string{"--reasoning-budget", "0"},
		Note: "Tiny and quick: classify, route, pick an option. Weak at long answers.", Roles: []string{"decider"}},
	{ID: "qwen3.5-2b", Label: "Qwen3.5 2B", Family: "Qwen", ParamsB: 2, Quant: "Q4_K_M",
		Repo: "unsloth/Qwen3.5-2B-GGUF", Revision: "f6d5376be1edb4d416d56da11e5397a961aca8ae", RepoFile: "Qwen3.5-2B-Q4_K_M.gguf",
		SHA256: "aaf42c8b7c3cab2bf3d69c355048d4a0ee9973d48f16c731c0520ee914699223", Size: 1280835840,
		Licence: "Apache-2.0", LicenceURL: apache, Ctx: 16384, Tools: true, Args: []string{"--reasoning-budget", "0"},
		Note: "Small and fast on a CPU: short summaries, extraction, decisions.", Roles: []string{"decider", "small"}},
	{ID: "smollm3-3b", Label: "SmolLM3 3B", Family: "SmolLM", ParamsB: 3, Quant: "Q4_K_M",
		Repo: "ggml-org/SmolLM3-3B-GGUF", Revision: "4965cb60b150737b68a0408c36aeefb65078f894", RepoFile: "SmolLM3-Q4_K_M.gguf",
		SHA256: "8334b850b7bd46238c16b0c550df2138f0889bf433809008cc17a8b05761863e", Size: 1915305312,
		Licence: "Apache-2.0", LicenceURL: apache, Ctx: 16384, Tools: true,
		Note: "Hugging Face's fully open 3B model (open data and recipe); English, French, Spanish, German, Italian, Portuguese.",
		Roles: []string{"small"}},
	{ID: "granite-4.2-3b", Label: "Granite 4.2 3B", Family: "Granite", ParamsB: 3, Quant: "Q4_K_M",
		Repo: "ibm-granite/granite-4.2-3b-GGUF", Revision: "c40945d71cd90f249a56985e8155551a9188dc30", RepoFile: "granite-4.2-3b-Q4_K_M.gguf",
		SHA256: "e0406663965846ae22a403456eb826ccce5f450840491f71952f18a7cb78e7d5", Size: 2244011552,
		Licence: "Apache-2.0", LicenceURL: apache, Ctx: 16384, Tools: true,
		Note: "IBM's small business model: reliable tool calls and extraction.", Roles: []string{"small", "admin"}},
	{ID: "phi-4-mini", Label: "Phi-4 mini (3.8B)", Family: "Phi", ParamsB: 3.8, Quant: "Q4_K_M",
		Repo: "unsloth/Phi-4-mini-instruct-GGUF", Revision: "78eb92a46fc37e6b524df991ed9aca9bc6aa7b80", RepoFile: "Phi-4-mini-instruct-Q4_K_M.gguf",
		SHA256: "88c00229914083cd112853aab84ed51b87bdf6b9ce42f532d8c85c7c63b1730a", Size: 2491874272,
		Licence: "MIT", LicenceURL: mit, Ctx: 16384, Tools: false,
		Note: "Microsoft's small reasoning model; tools through constrained JSON.", Roles: []string{"admin", "small"}},
	{ID: "qwen3.5-4b", Label: "Qwen3.5 4B", Family: "Qwen", ParamsB: 4, Quant: "Q4_K_M",
		Repo: "unsloth/Qwen3.5-4B-GGUF", Revision: "e87f176479d0855a907a41277aca2f8ee7a09523", RepoFile: "Qwen3.5-4B-Q4_K_M.gguf",
		SHA256: "00fe7986ff5f6b463e62455821146049db6f9313603938a70800d1fb69ef11a4", Size: 2740937888,
		Licence: "Apache-2.0", LicenceURL: apache, Ctx: 16384, Tools: true, Args: []string{"--reasoning-budget", "0"},
		Note: "The best all-rounder under 5 GB: the offline chat fallback on the development box.", Roles: []string{"offline", "small", "chat"}},
	{ID: "gemma-4-e2b", Label: "Gemma 4 E2B", Family: "Gemma", ParamsB: 2, Quant: "Q4_0",
		Repo: "ggml-org/gemma-4-E2B-it-GGUF", Revision: "2a8538c2e2d4687953a86c422c7c623cfd022880", RepoFile: "gemma-4-E2B-it-Q4_0.gguf",
		SHA256: "8e30dff3ac4c8434c49a7036fa15564bdbb6044e42bf04550bf1a096ad7e6a52", Size: 2841481184,
		Licence: "Apache-2.0", LicenceURL: apache, Ctx: 16384, Tools: true,
		Note: "Google's on-device model (2B effective): good writing and many languages.", Roles: []string{"small"}},
	{ID: "gemma-4-e4b", Label: "Gemma 4 E4B", Family: "Gemma", ParamsB: 4, Quant: "Q4_0",
		Repo: "ggml-org/gemma-4-E4B-it-GGUF", Revision: "8903cb408c7df39cde2ed15fac397e6d7be92951", RepoFile: "gemma-4-E4B-it-Q4_0.gguf",
		SHA256: "a555b900214b477d8880e7832e0b8925e139b0159640036b09fe472b6f2097f2", Size: 4590807392,
		Licence: "Apache-2.0", LicenceURL: apache, Ctx: 16384, Tools: true,
		Note: "Gemma 4's larger on-device model (4B effective).", Roles: []string{"chat", "offline"}},
	{ID: "qwen3-8b", Label: "Qwen3 8B", Family: "Qwen", ParamsB: 8, Quant: "Q4_K_M",
		Repo: "Qwen/Qwen3-8B-GGUF", Revision: "7c41481f57cb95916b40956ab2f0b139b296d974", RepoFile: "Qwen3-8B-Q4_K_M.gguf",
		SHA256: "d98cdcbd03e17ce47681435b5150e34c1417f50b5c0019dd560e4882c5745785", Size: 5027783488,
		Licence: "Apache-2.0", LicenceURL: apache, Ctx: 16384, Tools: true, Args: []string{"--reasoning-budget", "0"},
		Note: "Qwen's own 8B build: strong chat and tools; wants a 6-8 GB GPU.", Roles: []string{"chat"}},
	{ID: "granite-4.2-8b", Label: "Granite 4.2 8B", Family: "Granite", ParamsB: 8, Quant: "Q4_K_M",
		Repo: "ibm-granite/granite-4.2-8b-GGUF", Revision: "93f3f6a8938ee922b784cf4e5b4203cd3428df8f", RepoFile: "granite-4.2-8b-Q4_K_M.gguf",
		SHA256: "16a9369d0805f80b7377d25d87f937a90c05dc04ad79173a52001e42c9aab311", Size: 5347917952,
		Licence: "Apache-2.0", LicenceURL: apache, Ctx: 16384, Tools: true,
		Note: "IBM's 8B: long documents, careful tool use; wants an 8 GB GPU (partly on the CPU with 6 GB).", Roles: []string{"chat"}},
}

// CatalogEntry finds a catalog entry by id.
func CatalogEntry(id string) *ChatEntry {
	for i := range ChatCatalog {
		if ChatCatalog[i].ID == id {
			return &ChatCatalog[i]
		}
	}
	return nil
}

// Recommend picks one catalog model for a machine with ramMB of memory and gpuFreeMB free on its GPU (0: none),
// and says why: the largest that runs at a usable speed and leaves room for the search models.
func Recommend(ramMB, gpuFreeMB int) (*ChatEntry, string) {
	pick := func(id, why string) (*ChatEntry, string) { return CatalogEntry(id), why }
	switch {
	case gpuFreeMB >= 7500:
		return pick("qwen3-8b", "your GPU has room for an 8B model beside the search models")
	case gpuFreeMB >= 4500:
		return pick("qwen3.5-4b", "fits on your GPU together with the search models")
	case ramMB >= 15000:
		return pick("qwen3.5-4b", "runs on the CPU; with 16 GB of memory a 4B model is the best trade of quality and speed")
	case ramMB >= 7000:
		return pick("qwen3.5-2b", "small enough to answer at a usable speed on the CPU")
	}
	return pick("qwen3.5-0.8b", "the smallest: this computer has little memory to spare")
}
