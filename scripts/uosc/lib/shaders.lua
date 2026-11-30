--[[ Shader presets for the uosc Shaders menu. Controls mpv's
existing `glsl-shaders` property; doesn't touch the shader pipeline. ]]

-- shortcut: presets mirror input.conf by hand, update both together when a stack changes.
local shader_presets = {
	{ id = "artcnn",  title = "ArtCNN",     hint = "Heaviest SISR model for animated content", shaders = { "ArtCNN_C4F16.glsl" } },
	{
		id = 'anime4k-a',
		title = 'Anime4K: Mode A',
		hint = 'Optimized for 1080p Anime; Heavy',
		shaders = {
			'Anime4K_Clamp_Highlights.glsl', 'Anime4K_Darken_HQ.glsl', 'Anime4K_Restore_CNN_L.glsl',
			'Anime4K_Upscale_CNN_x2_L.glsl', 'Anime4K_AutoDownscalePre_x2.glsl',
			'Anime4K_AutoDownscalePre_x4.glsl', 'Anime4K_Upscale_CNN_x2_L.glsl',
		},
	},
	{
		id = 'anime4k-b',
		title = 'Anime4K: Mode B',
		hint = 'Optimized for 720p Anime',
		shaders = {
			'Anime4K_Clamp_Highlights.glsl', 'Anime4K_Darken_HQ.glsl', 'Anime4K_Restore_CNN_Soft_L.glsl',
			'Anime4K_Upscale_CNN_x2_L.glsl', 'Anime4K_AutoDownscalePre_x2.glsl',
			'Anime4K_AutoDownscalePre_x4.glsl', 'Anime4K_Upscale_CNN_x2_L.glsl',
		},
	},
	{
		id = 'anime4k-aa',
		title = 'Anime4K: Mode A+A',
		hint = 'Applies Mode A twice',
		shaders = {
			'Anime4K_Clamp_Highlights.glsl', 'Anime4K_Darken_HQ.glsl', 'Anime4K_Restore_CNN_L.glsl',
			'Anime4K_Upscale_CNN_x2_L.glsl', 'Anime4K_Restore_CNN_L.glsl',
			'Anime4K_AutoDownscalePre_x2.glsl', 'Anime4K_AutoDownscalePre_x4.glsl',
			'Anime4K_Upscale_CNN_x2_L.glsl',
		},
	},
	{
		id = 'anime4k-bb',
		title = 'Anime4K: Mode B+B',
		hint = 'Applies Mode B twice',
		shaders = {
			'Anime4K_Clamp_Highlights.glsl', 'Anime4K_Darken_HQ.glsl', 'Anime4K_Restore_CNN_Soft_L.glsl',
			'Anime4K_Upscale_CNN_x2_L.glsl', 'Anime4K_AutoDownscalePre_x2.glsl',
			'Anime4K_AutoDownscalePre_x4.glsl', 'Anime4K_Restore_CNN_Soft_L.glsl',
			'Anime4K_Upscale_CNN_x2_L.glsl',
		},
	},
	{ id = "acnet",   title = "ACNet_f8b4", hint = "Lightweight VGG-style network for anime",  shaders = { "ACNet.glsl" } },
	{ id = "fsrcnnx", title = "FSRCNNX_x2", hint = "TensorFlow Fast Super-Resolution CNN",     shaders = { "FSRCNNX_x2_8-0-4-1.glsl" } },
	{
		id = 'fsr',
		title = 'AMD FidelityFX',
		hint = 'AMD FSR 2.0',
		shaders = { 'FSR.glsl', 'CAS-scaled.glsl' },
	},
	{
		id = 'nv',
		title = 'NVScaler',
		hint = 'NVIDIA DLSS-like upscaler and sharpener',
		shaders = { 'NVScaler.glsl' },
	},
	{
		id = 'qmmsgsr',
		title = 'Qualcomm Game Super Resolution',
		hint = 'Qualcomm Snapdragon GSR',
		shaders = { 'Qualcomm-SGSR.glsl' },
	},
}

---@param raw any `glsl-shaders` value in native form (table, string, or nil).
---@return string[] Normalized absolute paths, never throws.
function get_current_shader_list(raw)
	if type(raw) == 'string' then raw = raw == '' and {} or split(raw, ';') end
	if type(raw) ~= 'table' then
		if raw ~= nil then msg.warn('Ignoring invalid glsl-shaders value: ' .. utils.to_string(raw)) end
		return {}
	end
	local list = {}
	for _, path in ipairs(raw) do
		if type(path) == 'string' and path ~= '' then list[#list + 1] = normalize_path(path) end
	end
	return list
end

---@param current string[] Normalized current stack.
---@return table|nil The preset whose expanded stack exactly matches, or nil.
function find_active_shader_preset(current)
	for _, preset in ipairs(shader_presets) do
		if #preset.shaders == #current then
			local same = true
			for i, file in ipairs(preset.shaders) do
				local expanded = normalize_path(mp.command_native({ 'expand-path', '~~/shaders/' .. file }))
				if expanded ~= current[i] then
					same = false
					break
				end
			end
			if same then return preset end
		end
	end
end

---@param id string Preset id from `shader_presets`.
function apply_shader_preset(id)
	local _, preset = itable_find(shader_presets, function(p) return p.id == id end)
	if not preset then
		msg.error('Unknown shader preset: ' .. tostring(id))
		return
	end
	local expanded = {}
	for _, file in ipairs(preset.shaders) do
		local path = mp.command_native({ 'expand-path', '~~/shaders/' .. file })
		local info = utils.file_info(path)
		if not info or not info.is_file then
			msg.error('Shader file missing, stack unchanged: ' .. path)
			mp.commandv('show-text', t('Shader file missing: ') .. file, 4000)
			return
		end
		expanded[#expanded + 1] = path
	end
	local ok, err = mp.set_property_native('glsl-shaders', expanded)
	if ok then
		mp.commandv('show-text', preset.title, 2000)
	else
		msg.error('Couldn\'t set glsl-shaders: ' .. utils.to_string(err))
		mp.commandv('show-text', t('Couldn\'t apply shaders, see console for details.'), 4000)
	end
end

function clear_shader_stack()
	-- Same op as input.conf CTRL+0 on this build.
	mp.command('change-list glsl-shaders clr ""')
	mp.commandv('show-text', t('GLSL shaders cleared'), 2000)
end

---@param list any Raw `glsl-shaders` native value from the property observer.
---@return MenuDataItem[] items
---@return number selected_index
function serialize_shader_menu_items(list)
	local current = get_current_shader_list(list)
	local active = #current > 0 and find_active_shader_preset(current) or nil
	local items, selected_index = {}, 1
	for _, preset in ipairs(shader_presets) do
		items[#items + 1] = {
			title = t(preset.title),
			hint = preset.hint,
			value = preset.id,
			active = active and active.id == preset.id or nil,
		}
		if active and active.id == preset.id then selected_index = #items end
	end
	items[#items].separator = true
	if #current > 0 and not active then
		items[#items + 1] = {
			title = t('Custom stack') .. ' (' .. #current .. ')',
			hint = t('current'),
			selectable = false,
			muted = true,
			italic = true,
		}
	end
	items[#items + 1] = {
		title = t('No shader'),
		hint = 'Clear all shaders',
		value = '{clear}',
		active = #current == 0 or nil,
	}
	if #current == 0 then selected_index = #items end
	return items, selected_index
end

---@param event MenuEventActivate
function handle_shader_menu_activate(event)
	if event.value == '{clear}' then
		clear_shader_stack()
	else
		apply_shader_preset(event.value)
	end
end
