# Builds libengine.a: Tracktion Engine + JUCE modules + our C shim, as one static
# library for CGo to link. No CMake/Projucer: each JUCE module is a single
# translation unit (juce_x.mm / juce_x.cpp), so we compile them directly.

TE      := third_party/tracktion_engine/modules
JUCE    := $(TE)/juce/modules
MACOS_MIN := 13.0

# ARCHS: what build/libengine.a holds. arm64 alone by default (fast); for a
# release, ARCHS="arm64 x86_64" makes it universal, so the Go host can be built
# for Apple Silicon and Intel and joined with lipo. Each architecture is built
# by a sub-make with ARCH set; arm64 objects stay in build/ as before.
ARCHS ?= arm64
ARCH  ?= arm64
BUILD := $(if $(filter arm64,$(ARCH)),build,build/$(ARCH))

JUCE_MODULES := juce_core juce_audio_basics juce_events juce_audio_devices juce_graphics \
                juce_data_structures juce_gui_basics juce_gui_extra \
                juce_audio_processors_headless juce_audio_processors juce_audio_formats \
                juce_audio_utils juce_dsp juce_osc
TE_MODULES   := tracktion_graph tracktion_engine tracktion_core

DEFS := -DJUCE_GLOBAL_MODULE_SETTINGS_INCLUDED=1 \
        $(foreach m,$(JUCE_MODULES) $(TE_MODULES),-DJUCE_MODULE_AVAILABLE_$(m)=1) \
        -DJUCE_STANDALONE_APPLICATION=0 \
        -DJUCE_PLUGINHOST_AU=1 -DJUCE_PLUGINHOST_VST3=0 \
        -DJUCE_WEB_BROWSER=0 -DJUCE_USE_CURL=0 \
        -DJUCE_STRICT_REFCOUNTEDPOINTER=1 -DJUCE_MODAL_LOOPS_PERMITTED=0 \
        -DJUCE_SILENCE_XCODE_15_LINKER_WARNING=1 \
        -DTRACKTION_LOG_DEVICES=0 -DNDEBUG=1 \
        -D_LIBCPP_HARDENING_MODE=_LIBCPP_HARDENING_MODE_FAST

CXXFLAGS := -std=c++20 -O2 -g0 -arch $(ARCH) -mmacosx-version-min=$(MACOS_MIN) \
            -fno-aligned-allocation -w $(DEFS) -I$(JUCE) -I$(TE) -Iinclude

CFLAGS := -O2 -g0 -arch $(ARCH) -mmacosx-version-min=$(MACOS_MIN) -w $(DEFS) -I$(JUCE) -I$(TE)

# JUCE module rule: every .c/.cpp/.mm at a module's root is a translation unit;
# on macOS X.mm replaces X.cpp; other-platform and x86 SIMD variants are skipped.
mod_all  = $(wildcard $(JUCE)/$(1)/*.c $(JUCE)/$(1)/*.cpp $(JUCE)/$(1)/*.mm)
mod_skip = $(patsubst %.mm,%.cpp,$(filter %.mm,$(1))) \
           $(filter %_windows.cpp %_linux.cpp %_android.cpp %_ios.cpp,$(1)) \
           $(if $(filter x86_64,$(ARCH)),,$(filter %_avx2.c %_sse41.c,$(1)))
# x86 SIMD variants (libwebp) need their instruction sets enabled.
simd = $(if $(filter %_avx2.c,$(1)),-mavx2,$(if $(filter %_sse41.c,$(1)),-msse4.1))
mod_srcs = $(filter-out $(call mod_skip,$(1)),$(1))
JUCE_SRCS := $(foreach m,$(JUCE_MODULES),$(call mod_srcs,$(call mod_all,$(m))))
TE_SRCS   := $(wildcard $(TE)/tracktion_engine/tracktion_engine_*.cpp) \
             $(TE)/tracktion_graph/tracktion_graph.cpp $(TE)/tracktion_core/tracktion_core.cpp
OWN_SRCS  := src/engine_c_api.cpp src/coreaudio_inputs.cpp

obj = $(BUILD)/$(basename $(notdir $(1))).o
LIB_OBJS := $(foreach s,$(JUCE_SRCS) $(TE_SRCS),$(call obj,$(s)))
OWN_OBJS := $(foreach s,$(OWN_SRCS),$(call obj,$(s)))

.PHONY: all arch-lib clean clean-own
# build/libengine.a: every architecture in ARCHS, replaced only when it
# changes (the Go build keys on its hash).
all:
	@for a in $(ARCHS); do $(MAKE) --no-print-directory ARCH=$$a arch-lib || exit 1; done
	@libs="$(foreach a,$(ARCHS),build/libengine-$(a).a)"; \
	if [ $(words $(ARCHS)) = 1 ]; then cp $$libs build/libengine.new.a; \
	else lipo -create $$libs -output build/libengine.new.a; fi; \
	if cmp -s build/libengine.new.a build/libengine.a; then rm build/libengine.new.a; \
	else mv build/libengine.new.a build/libengine.a; echo "  LIB libengine.a ($(ARCHS))"; fi

arch-lib: build/libengine-$(ARCH).a

build/libengine-$(ARCH).a: $(LIB_OBJS) $(OWN_OBJS)
	@rm -f $@
	libtool -static -o $@ $^ 2>/dev/null

$(BUILD):
	mkdir -p $@
ifneq ($(BUILD),build)
build/libengine-$(ARCH).a: | build
build:
	mkdir -p $@
endif

define compile_rule
$(call obj,$(1)): $(1) | $(BUILD)
	@echo "  CXX $$(notdir $$<)"
	@$(if $(filter %.c,$(1)),clang $(CFLAGS) $(call simd,$(1)),clang++ $(CXXFLAGS) $(if $(filter %.mm,$(1)),-x objective-c++)) -c $$< -o $$@
endef
$(foreach s,$(JUCE_SRCS) $(TE_SRCS),$(eval $(call compile_rule,$(s))))

$(BUILD)/engine_c_api.o: src/engine_c_api.cpp include/engine_c_api.h src/coreaudio_inputs.h src/effects.h src/plugins.h src/tempo.h | $(BUILD)
	@echo "  CXX $(notdir $<)"
	@clang++ $(CXXFLAGS) -Wall -Wextra -x objective-c++ -c $< -o $@

$(BUILD)/coreaudio_inputs.o: src/coreaudio_inputs.cpp src/coreaudio_inputs.h | $(BUILD)
	@echo "  CXX $(notdir $<)"
	@clang++ $(CXXFLAGS) -Wall -Wextra -c $< -o $@

# Frameworks the Go linker needs (printed for the cgo LDFLAGS).
frameworks:
	@echo Accelerate AudioToolbox Cocoa CoreAudio CoreAudioKit CoreMIDI DiscRecording Foundation IOKit QuartzCore Security WebKit

clean-own:
	rm -f $(OWN_OBJS) build/libengine*.a
clean:
	rm -rf $(BUILD)
