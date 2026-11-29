.PHONY : dev build
.DEFAULT_GOAL := dev # -> just make

dev:
# 	@set -a && . ./.env && set +a &&
		@go run \
			-ldflags "-X 'yamanode/lib/info/version.version=dev' \
			-X 'yamanode/lib/info/version.source=local'" \
			. $(ARGS)