.PHONY : dev-client client-init
.DEFAULT_GOAL := dev-client # -> just make

# data in manual/ will attempt to be parsed & loaded upon startup
client-init:
	@mkdir -p client-data/songs client-data/manual && \
		{ [ ! -L client-data/client-data ] || rm client-data/client-data; } && \
		ln -srfn client-data client/data && \
		touch client/settings.toml

dev-client: client-init
	@make -C client/ dev
