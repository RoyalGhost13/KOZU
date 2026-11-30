std = luajit
globals = { "mp" }
max_line_length = 120
ignore = {
	"self", -- class fields
	"212", -- unused arguments on overrides
}
exclude_files = {
	"tests/mp_mock.lua",
}
