FROM nginx:1.27-alpine

# The official image renders /etc/nginx/templates/*.template into conf.d at
# start, replacing only the variables named by the filter. Everything else
# ($host and the rest) is left for nginx.
ENV NGINX_ENVSUBST_FILTER=^DTW_ \
    DTW_SCEP_PROVISIONER=device-trust-scep
COPY default.conf.template /etc/nginx/templates/default.conf.template
