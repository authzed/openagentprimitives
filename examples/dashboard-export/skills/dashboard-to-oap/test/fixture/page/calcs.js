const shared = "its own scope"; dash.calc("total", {inputs: ["signups"], fn: (s) => s.filter((r) => dash.params().view !== "big" || r.n > 5).reduce((a, r) => a + r.n, 0)});
