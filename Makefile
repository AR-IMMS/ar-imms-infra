ifeq ($(OS),Windows_NT)
PYTHON ?= python
else
PYTHON ?= python3
endif
PROFILE ?= normal

.PHONY: setup up down

setup up down:
	$(PYTHON) scripts/bootstrap.py $@ --profile $(PROFILE)
