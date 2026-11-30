--[[ Named color themes for the uosc Themes menu. Selection
-- persists across restarts in `uosc-theme.txt` next to this script, and the
-- `theme=` script-opt pins the startup theme when set. `color=` remains the
-- fallback/custom palette. ]]

-- Source palettes use the same legacy keys as `color=` so they go through
-- the same parser and legacy-to-M3 mapping in `update_config()`.
local themes = {
	{
		id = 'default',
		title = 'Default',
		hint = 'Built-in palette',
		colors = {
			foreground = 'ffffff',
			foreground_text = '000000',
			background = '000000',
			background_text = 'ffffff',
			curtain = '111111',
			success = 'a5e075',
			error = 'ff616e',
		},
	},
	{
		id = 'rose',
		title = 'Rose',
		hint = 'Dark mode',
		colors = {
			foreground = 'fc9399',
			foreground_text = '2a1314',
			background = '47232b',
			background_text = 'ffdede',
			curtain = '111111',
			success = 'd3f589',
			error = 'f87859',
		},
	},
	{
		id = 'lime',
		title = 'Lime',
		hint = 'Dark mode',
		colors = {
			foreground = 'aafbae',
			foreground_text = '151e0a',
			background = '183821',
			background_text = 'defbba',
			curtain = '111111',
			success = 'd3f589',
			error = 'f87859',
		},
	},
	{
		id = "mango",
		title = "Mango",
		hint = "Dark mode",
		colors = {
			foreground = "fbb556",
			foreground_text = "251805",
			background = "4b2e0f",
			background_text = "ffe5b4",
			curtain = "111111",
			success = "d3f589",
			error = "f87859",
		},
	},
	{
		id = "lavender",
		title = "Lavender",
		hint = "Dark mode",
		colors = {
			foreground = "adaaff",
			foreground_text = "1e162a",
			background = "302a4a",
			background_text = "ece2fc",
			curtain = "111111",
			success = "d3f589",
			error = "f87859",
		},
	},
	{
		id = "ocean",
		title = "Ocean",
		hint = "Dark mode",
		colors = {
			foreground = "71ffe2",
			foreground_text = "002025",
			background = "00383a",
			background_text = "a8ffec",
			curtain = "111111",
			success = "d3f589",
			error = "f87859",
		},
	},
}

-- Runtime selection. A named id sets `theme_override`; nil means `color=` wins.
theme_override = nil
active_theme_id = 'default'

---@param id string
---@return table|nil
function find_theme(id)
	local _, theme = itable_find(themes, function(t) return t.id == id end)
	return theme
end

---@param theme table
---@return string `color=`-style list fed through the shared parser.
function theme_color_string(theme)
	local keys = { 'foreground', 'foreground_text', 'background', 'background_text',
		'curtain', 'success', 'error' }
	local parts = {}
	for _, key in ipairs(keys) do parts[#parts + 1] = key .. '=' .. theme.colors[key] end
	return table.concat(parts, ',')
end

-- Compare the resolved runtime palette against a theme's source palette.
---@param theme table
---@return boolean
function theme_matches_runtime(theme)
	for key, hex in pairs(theme.colors) do
		local expected = serialize_rgba(hex).color:lower()
		local role = ({ foreground = 'primary', foreground_text = 'on_primary', background = 'surface',
			background_text = 'on_surface' })[key] or key
		if (config.color[role] or ''):lower() ~= expected then return false end
	end
	return true
end

-- Where the menu selection persists. Sidecar next to this script keeps it
-- portable and avoids editing `uosc.conf` from Lua.
function theme_store_path()
	return join_path(mp.get_script_directory(), 'uosc-theme.txt')
end

function read_saved_theme()
	local file = io.open(theme_store_path(), 'r')
	if not file then return nil end
	local id = file:read('*l')
	file:close()
	if id then
		id = id:match('^%s*(.-)%s*$')
		if id == '' then return nil end
		return id
	end
	return nil
end

function write_saved_theme(id)
	-- A pinned `theme=` wins on next restart, so don't bother writing the file.
	if options.theme ~= nil and options.theme ~= '' then return end
	if id == '{custom}' then
		os.remove(theme_store_path())
		return
	end
	local file = io.open(theme_store_path(), 'w')
	if file then
		file:write(id .. '\n')
		file:close()
	end
end

-- Set after startup and whenever `color=` is restored: named match or custom.
function detect_active_theme()
	for _, theme in ipairs(themes) do
		if theme_matches_runtime(theme) then return theme.id end
	end
	return 'default'
end

function init_theme_state()
	-- 1. Explicit `theme=` pin wins over everything.
	if options.theme ~= nil and options.theme ~= '' then
		if find_theme(options.theme) then
			theme_override = theme_color_string(find_theme(options.theme))
			update_config()
			active_theme_id = options.theme
			return
		end
		theme_override = nil
		update_config()
		active_theme_id = detect_active_theme()
		return
	end
	-- 2. Menu selection from the previous session.
	local saved = read_saved_theme()
	if saved ~= nil and find_theme(saved) then
		theme_override = theme_color_string(find_theme(saved))
		update_config()
		active_theme_id = saved
		return
	end
	-- 3. Fresh start: `color=` decides (named match or custom).
	active_theme_id = options.color == '' and 'default' or detect_active_theme()
	-- A startup `color=` matching a theme needs no override; custom stays override-free too.
	theme_override = nil
end

---@param id string Theme id or '{custom}' to restore `color=`.
function apply_theme(id)
	if id == '{custom}' then
		theme_override = nil
		update_config()
		active_theme_id = detect_active_theme()
	else
		local theme = find_theme(id)
		if not theme then
			msg.error('Unknown theme: ' .. tostring(id))
			return
		end
		theme_override = theme_color_string(theme)
		update_config()
		active_theme_id = id
	end
	write_saved_theme(id)
	-- Controls rebuild their buttons on `options`, dropping stale fg/bg captures;
	-- TopBar/Menu/Timeline/Volume/Speed render from fg/bg live.
	Elements:trigger('options')
	Elements:update_proximities()
	request_render()
end

---@return MenuDataItem[] items
---@return integer selected_index
function serialize_theme_menu_items()
	local items, selected_index = {}, 1
	for _, theme in ipairs(themes) do
		items[#items + 1] = {
			title = t(theme.title),
			hint = theme.hint,
			value = theme.id,
			active = active_theme_id == theme.id or nil,
			keep_open = true,
		}
		if active_theme_id == theme.id then selected_index = #items end
	end
	if active_theme_id == 'custom' then
		items[#items].separator = true
		items[#items + 1] = {
			title = t('Custom colors'),
			hint = t('current color='),
			value = '{custom}',
			active = true,
			keep_open = true,
		}
		selected_index = #items
	end
	return items, selected_index
end

---@param event MenuEventActivate
---@param menu Menu
function handle_theme_menu_activate(event, menu)
	apply_theme(event.value)
	menu:update_items(serialize_theme_menu_items())
end
