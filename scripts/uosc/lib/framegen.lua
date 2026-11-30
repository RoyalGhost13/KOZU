--[[ Display interpolation. Temporal interpolation with stock mpv
-- only: interpolation, video-sync=display-resample, tscale and the sync
-- timing bounds. Not neural/flow frame generation; never touches speed,
-- vf=fps filters, or the shader stack. Rates are re-measured for every menu
-- open and relevant property change, targets are validated against them,
-- and when the display ceiling drops below the target or playback eligibility
-- is lost, the feature restores the exact prior option values. ]]

framegen_options = {
	mode = 'off',
	kernel = 'oversample',
	multipliers = '2,2.5',
	targets = '48,50,60,72,90,100,120,144',
	max_video_change = 1,
	reset_on_file_change = 'yes',
}
opt.read_options(framegen_options, 'kozu-framegen')

framegen_owned_options = {
	'interpolation', 'video-sync', 'tscale', 'interpolation-threshold',
	'video-sync-max-factor', 'video-sync-max-video-change', 'video-sync-max-audio-change',
}

framegen_kernels = {
	{key = 'oversample', title = 'Oversample', hint = 'sharpest, least blur'},
	{key = 'mitchell', title = 'Mitchell', hint = 'balanced, general use'},
	{key = 'catmull_rom', title = 'Catmull-Rom', hint = 'sharper, prone to ringing'},
	{key = 'linear', title = 'Linear', hint = 'softest smooth motion'},
	{key = 'gaussian', title = 'Gaussian', hint = 'soft'},
	{key = 'bicubic', title = 'Bicubic', hint = 'blurriest choice'},
}

local framegen_rate_tolerance = 0.01 -- absorbs 59.94 vs 60 reporting

local function framegen_valid_rate(value)
	return type(value) == 'number' and value == value and value > 0 and value < math.huge
end

local function framegen_parse_rate_list(raw, fallback)
	local values, seen = {}, {}
	for token in (raw or ''):gmatch('[^,%s]+') do
		local value = tonumber(token)
		if framegen_valid_rate(value) and not seen[value] then
			seen[value] = true
			values[#values + 1] = value
		end
	end
	table.sort(values)
	return #values > 0 and values or fallback
end

framegen = {
	active = false, -- snapshot taken, feature owns its options
	mode = nil, -- 'native' or the requested target FPS as a number
	kernel = 'oversample',
	multipliers = {},
	targets = {},
	source_fps = nil, source_approx = false, display_fps = nil,
	eligible = false, reason = 'no file',
	snapshot = nil, applied = nil, adopted = nil, applying = false, menu = nil,
	pending_native = nil,
	menu_targets = {}, -- index -> validated target FPS for '{t:n}' values
	menu_multipliers = {},
}

framegen.multipliers = framegen_parse_rate_list(framegen_options.multipliers, {2, 2.5})
framegen.targets = framegen_parse_rate_list(framegen_options.targets, {48, 50, 60, 72, 90, 100, 120, 144})
local configured_kernel = framegen_options.kernel
for _, kernel in ipairs(framegen_kernels) do
	if kernel.key == configured_kernel then framegen.kernel = kernel.key break end
end
framegen_options.max_video_change = clamp(0.01, tonumber(framegen_options.max_video_change) or 1, 10)
framegen_options.reset_on_file_change = framegen_options.reset_on_file_change ~= 'no'

function framegen_measure()
	local function property_rate(...)
		for _, name in ipairs({...}) do
			local value = mp.get_property_native(name)
			if framegen_valid_rate(value) then return value end
		end
	end

	local est = property_rate('estimated-vf-fps')
	local track_fps, container_fps = nil, nil
	for _, track in ipairs(mp.get_property_native('track-list') or {}) do
		if track.type == 'video' and track.selected then
			track_fps = framegen_valid_rate(track['demux-fps']) and track['demux-fps'] or nil
		end
	end
	container_fps = property_rate('container-fps')
	local source = est or track_fps or container_fps
	-- Marks the source approximate when measured rate disagrees with the
	-- container/track rate, typical for VFR or unstable telecine.
	local reference = track_fps or container_fps
	local approx = source and reference and math.abs(source - reference) / reference > 0.02
	local display = property_rate('estimated-display-fps', 'display-fps')
	if not display then
		local override = mp.get_property_native('display-fps-override')
		if framegen_valid_rate(override) then display = override end
	end

	local source_rate_changed = not (framegen_valid_rate(source)
			and framegen_valid_rate(framegen.source_fps)
			and math.abs(source - framegen.source_fps) < 0.05)
		or not (framegen_valid_rate(display)
			and framegen_valid_rate(framegen.display_fps)
			and math.abs(display - framegen.display_fps) < 0.5)
		or approx ~= framegen.source_approx

	local old_eligible, old_reason = framegen.eligible, framegen.reason
	if state.is_image then
		framegen.eligible, framegen.reason = false, t('image playback')
	elseif not state.is_video or state.is_audio then
		framegen.eligible, framegen.reason = false, t('audio-only file (including cover art)')
	elseif mp.get_property_native('vid') == 'no' then
		framegen.eligible, framegen.reason = false, t('video track disabled')
	elseif mp.get_property_native('video-params/interlaced') == true then
		-- Temporal interpolation amplifies combing without a verified deinterlace path.
		framegen.eligible, framegen.reason = false, t('interlaced input')
	elseif not framegen_valid_rate(source) then
		framegen.eligible, framegen.reason = false, t('no usable source FPS')
	elseif not framegen_valid_rate(display) then
		framegen.eligible, framegen.reason = false, t('display refresh rate unavailable')
	else
		framegen.eligible, framegen.reason = true, nil
	end

	framegen.source_fps, framegen.display_fps = source, display
	framegen.source_approx = approx or false
	return source_rate_changed or framegen.eligible ~= old_eligible or framegen.reason ~= old_reason
end

function framegen_target_valid(target)
	if not framegen_valid_rate(target) or not framegen.eligible then return false end
	local s, d = framegen.source_fps, framegen.display_fps
	return target > s * (1 + framegen_rate_tolerance)
		and target <= d * (1 + framegen_rate_tolerance)
end

local function framegen_set_option(name, value)
	if pcall(mp.set_property_native, name, value) then
		framegen.applied[name] = value
		return true
	end
	msg.warn('could not set ' .. name)
	return false
end

function framegen_activate(mode)
	if not framegen.eligible then return end
	if mode ~= 'native' then
		if not framegen_target_valid(mode) then
			mp.commandv('show-text', t('Interpolation target %s is not valid for this source and display.',
				string.format('%.4g', mode)))
			return
		end
	end
	if not framegen.snapshot then
		framegen.snapshot, framegen.applied, framegen.adopted = {}, {}, {}
		for _, name in ipairs(framegen_owned_options) do
			framegen.snapshot[name] = mp.get_property_native(name)
		end
	end
	framegen.applying = true
	local ok = true
	ok = framegen_set_option('video-sync', 'display-resample') and ok
	ok = framegen_set_option('interpolation', true) and ok
	ok = framegen_set_option('tscale', framegen.kernel) and ok
	if mode == 'native' then
		-- Standard mpv behavior: leave the timing bounds as the user had them.
		ok = framegen_set_option('video-sync-max-video-change', framegen.snapshot['video-sync-max-video-change']) and ok
		ok = framegen_set_option('video-sync-max-factor', framegen.snapshot['video-sync-max-factor']) and ok
	else
		-- A target cadence is expressed only as an allowed display-frames-per-
		-- video-frame factor; the target itself is a request, not a guarantee.
		ok = framegen_set_option('video-sync-max-video-change', framegen_options.max_video_change) and ok
		ok = framegen_set_option('video-sync-max-factor', clamp(1, round(framegen.display_fps / mode), 10)) and ok
	end
	framegen.applying = false
	if not ok then
		framegen_deactivate()
		mp.commandv('show-text', t('Display interpolation failed to apply; options restored.'))
		return
	end
	framegen.active = true
	framegen.mode = mode
end

function framegen_deactivate()
	if not framegen.snapshot then return end
	framegen.applying = true
	for name, value in pairs(framegen.snapshot) do
		-- Leave any option the user changed externally while active own its new value.
		if framegen.adopted[name] then
			framegen.applied[name] = nil
		else
			pcall(mp.set_property_native, name, value)
		end
	end
	framegen.applying = false
	framegen.snapshot, framegen.applied, framegen.adopted = nil, nil, nil
	framegen.active, framegen.mode = false, nil
end

function framegen_set_kernel(kernel)
	for _, known in ipairs(framegen_kernels) do
		if known.key == kernel then
			framegen.kernel = kernel
			if framegen.snapshot then pcall(mp.set_property_native, 'tscale', kernel) end
			return
		end
	end
end

-- Drops the feature when its assumption breaks under it: audio-only files,
-- lost rates, or a display ceiling that fell below the requested target.
function framegen_enforce()
	if not framegen.snapshot then return end
	local invalid = not framegen.eligible
		or (framegen.mode ~= 'native' and not framegen_target_valid(framegen.mode))
	if invalid then
		framegen_deactivate()
		mp.commandv('show-text', t('Display interpolation stopped; options restored.'))
	end
end

function framegen_menu_items()
	local items = {}
	local function mark(item) item.keep_open = true return item end

	local sync_state = framegen.snapshot ~= nil
	items[#items + 1] = mark({title = t('Off'), value = '{off}', active = not sync_state or nil})
	if not framegen.eligible then
		items[#items + 1] = {
			title = t('Controls unavailable: %s', framegen.reason or 'no file'),
			selectable = false, italic = true, muted = true,
		}
	else
		items[#items + 1] = mark({
			title = t('Native display interpolation'),
			hint = t('resample video toward the display refresh rate'),
			value = '{native}',
			active = sync_state and framegen.mode == 'native' or nil,
		})

		local targets, multipliers = {}, {}
		for _, target in ipairs(framegen.targets) do
			if framegen_target_valid(target) then targets[#targets + 1] = target end
		end
		for _, multiplier in ipairs(framegen.multipliers) do
			local target = framegen.source_fps * multiplier
			if framegen_target_valid(target) then multipliers[#multipliers + 1] = {m = multiplier, t = target} end
		end

		if #multipliers > 0 or #targets > 0 then
			items[#items + 1] = {separator = true}
			framegen.menu_multipliers = multipliers
			for index, entry in ipairs(multipliers) do
				items[#items + 1] = mark({
					title = string.format('%sx', string.format('%.3g', entry.m)),
					hint = string.format('%s fps target%s', string.format('%.4g', entry.t),
						framegen.source_approx and t(' (approx.)') or ''),
					value = '{m:' .. index .. '}',
					active = sync_state and framegen.mode == entry.t or nil,
				})
			end
			framegen.menu_targets = targets
			for index, target in ipairs(targets) do
				items[#items + 1] = mark({
					title = string.format('%s fps', string.format('%.4g', target)),
					hint = framegen.source_approx and t('approx. target') or nil,
					value = '{t:' .. index .. '}',
					active = sync_state and framegen.mode == target or nil,
				})
			end
			items[#items + 1] = {separator = true}
		else
			items[#items + 1] = {
				title = t('No valid target: source at or above the usable display rate'),
				selectable = false, italic = true, muted = true,
			}
		end

		local kernel_rows = {}
		for _, kernel in ipairs(framegen_kernels) do
			kernel_rows[#kernel_rows + 1] = mark({
				title = t(kernel.title),
				hint = t(kernel.hint),
				value = '{k:' .. kernel.key .. '}',
				active = framegen.kernel == kernel.key or nil,
			})
		end
		items[#items + 1] = {title = t('Temporal interpolation kernel'), items = kernel_rows}
	end

	if framegen_valid_rate(framegen.source_fps) or framegen_valid_rate(framegen.display_fps) then
		local status = {}
		if framegen_valid_rate(framegen.source_fps) then
			status[#status + 1] = t('Source: %s', string.format('%.4g', framegen.source_fps))
				.. (framegen.source_approx and t(' (approx.)') or '')
		end
		if framegen_valid_rate(framegen.display_fps) then
			status[#status + 1] = t('Display: %s', string.format('%.4g', framegen.display_fps))
		end
		if sync_state then
			status[#status + 1] = framegen.mode == 'native'
				and t('Target: display rate') or t('Target: %s', string.format('%.4g', framegen.mode))
			for _, known in ipairs(framegen_kernels) do
				if known.key == framegen.kernel then
					status[#status + 1] = t('Kernel: %s', known.title)
					break
				end
			end
			if mp.get_property_native('display-sync-active') then
				status[#status + 1] = t('Sync: display-resample active')
				local vsync_ratio = mp.get_property('vsync-ratio')
				if vsync_ratio and #vsync_ratio > 0 then
					status[#status + 1] = t('vsync-ratio: %s', vsync_ratio)
				end
			else
				status[#status + 1] = t('Sync: display-resample not active (mpv fell back)')
			end
		end
		items[#items + 1] = {title = table.concat(status, ', '), selectable = false, muted = true, italic = true}
	end

	return items
end

function framegen_refresh_menu()
	if framegen.menu and framegen.menu:is_alive() then
		framegen.menu:update_items(framegen_menu_items())
	end
end

function framegen_handle_menu_event(event)
	if event.type == 'activate' then
		local target_index = type(event.value) == 'string' and tonumber(event.value:match('^%{t:([%d]+)%}$')) or nil
		local multiplier_index = type(event.value) == 'string' and tonumber(event.value:match('^%{m:([%d]+)%}$')) or nil
		local kernel = type(event.value) == 'string' and event.value:match('^%{k:([%l_]+)%}$') or nil
		-- Payloads are indices into the validated lists, resolved again on use,
		-- so no menu-sourced string ever reaches an mpv option directly.
		if event.value == '{off}' then
			framegen_deactivate()
		elseif event.value == '{native}' then
			framegen_activate('native')
			if not framegen.active then
				mp.commandv('show-text', t('Display interpolation could not be enabled for this file.'))
			end
		elseif target_index and framegen.menu_targets[target_index] then
			framegen_activate(framegen.menu_targets[target_index])
		elseif multiplier_index and framegen.menu_multipliers[multiplier_index] then
			framegen_activate(framegen.menu_multipliers[multiplier_index].t)
		elseif kernel then
			framegen_set_kernel(kernel)
		end
		framegen_refresh_menu()
	elseif event.type == 'close' then
		framegen.menu = nil
	end
end

function open_framegen_menu()
	if Menu:is_open('framegen') then
		Menu:close()
		return
	end
	framegen_measure()
	framegen.menu = Menu:open({type = 'framegen', title = t('Display interpolation'), items = framegen_menu_items()},
		framegen_handle_menu_event)
end

function init_framegen()
	local function remeasure()
		if framegen_measure() then
			framegen_enforce()
			framegen_refresh_menu()
		end
		-- `mode=native` applies once per file, as soon as it is measurable;
		-- an explicit Off decision is never overridden.
		if framegen.pending_native and framegen.eligible then
			framegen.pending_native = nil
			framegen_activate('native')
		end
	end
	mp.observe_property('track-list', 'native', remeasure)
	mp.observe_property('fullscreen', 'bool', remeasure)
	mp.observe_property('estimated-display-fps', 'native', remeasure)
	mp.observe_property('display-fps', 'native', remeasure)
	mp.observe_property('display-fps-override', 'native', remeasure)
	-- Owned options are watched to detect edits made outside this feature; the
	-- applied values are not recorded while we ourselves write them.
	for _, name in ipairs(framegen_owned_options) do
		mp.observe_property(name, 'native', function(_, value)
			if not framegen.snapshot or framegen.applying or value == nil then return end
			if framegen.applied[name] ~= nil and value ~= framegen.applied[name] then
				framegen.adopted[name] = true
			end
		end)
	end
	mp.register_event('file-loaded', function()
		if framegen.snapshot and framegen_options.reset_on_file_change then framegen_deactivate() end
		if framegen_options.mode == 'native' then framegen.pending_native = true end
		framegen_measure()
		framegen_refresh_menu()
		if framegen.pending_native and framegen.eligible then
			framegen.pending_native = nil
			framegen_activate('native')
		end
	end)
end
