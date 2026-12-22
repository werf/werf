{% if include.header %}
{% assign header = include.header %}
{% else %}
{% assign header = "###" %}
{% endif %}
Publish bundle into the container registry. The command builds the images defined in the `werf.yaml` and publishes the Helm chart together with them.

The chart files are published as they are, with the chart name and version set from the repo and the tag. The publish-time inputs are stored in the `.werf-data` directory of the chart: the `--values`, the `--secret-values` (still encrypted, so no secret key is needed), the `--set*` params with the contents of the `--set-file` files, the `--patches`, the service values with the built images, the annotations, the labels and the release name and namespace. The built images are also listed in the `helm.sh/images` annotation of the `Chart.yaml`, which Helm-based tools read.

Published into container registry bundle can be rolled out by the `werf bundle apply` command, which applies the stored publish-time inputs the same way `werf converge` applies them.

{{ header }} Syntax

```shell
werf bundle publish [IMAGE_NAME...] [options]
```

{{ header }} Options

```shell
      --add-annotation=[]
            Add annotation to deploying resources (can specify multiple).
            Format: annoName=annoValue.
            Also, can be specified with $WERF_ADD_ANNOTATION or $WERF_ADD_ANNOTATION_* (e.g.        
            $WERF_ADD_ANNOTATION_1=annoName1=annoValue1,                                            
            $WERF_ADD_ANNOTATION_2=annoName2=annoValue2)
      --add-custom-tag=[]
            Set tag alias for the content-based tag.
            The alias may contain the following shortcuts:
            - %image%, %image_slug% or %image_safe_slug% to use the image name (necessary if there  
            is more than one image in the werf config);
            - %image_content_based_tag% to use a content-based tag.
            For cleaning custom tags and associated content-based tag are treated as one.
            Also can be defined with $WERF_ADD_CUSTOM_TAG or $WERF_ADD_CUSTOM_TAG_* (e.g.           
            $WERF_ADD_CUSTOM_TAG_1="%image%-tag1", $WERF_ADD_CUSTOM_TAG_2="%image%-tag2")
      --add-label=[]
            Add label to deploying resources (can specify multiple).
            Format: labelName=labelValue.
            Also, can be specified with $WERF_ADD_LABEL or $WERF_ADD_LABEL_* (e.g.                  
            $WERF_ADD_LABEL_1=labelName1=labelValue1, $WERF_ADD_LABEL_2=labelName2=labelValue2)
      --allow-includes-update=false
            Allow use includes latest versions (default $WERF_ALLOW_INCLUDES_UPDATE or false)
      --allowed-backend-storage-volume-usage=70
            Set allowed percentage or absolute value (e.g. 10GB) of backend (Docker or Buildah)     
            storage volume usage which will cause cleanup of least recently used local backend      
            images (default 70% or $WERF_ALLOWED_BACKEND_STORAGE_VOLUME_USAGE)
      --allowed-backend-storage-volume-usage-margin=5
            During cleanup of least recently used local backend (Docker or Buildah) images werf     
            would delete images until volume usage becomes below                                    
            "allowed-backend-storage-volume-usage - allowed-backend-storage-volume-usage-margin"    
            level (default 5% or $WERF_ALLOWED_BACKEND_STORAGE_VOLUME_USAGE_MARGIN)
      --allowed-local-cache-volume-usage=70
            Set allowed percentage or absolute value (e.g. 10GB) of local cache                     
            (~/.werf/local_cache by default) volume usage which will cause cleanup of least         
            recently used data from the local cache (default 70% or                                 
            $WERF_ALLOWED_LOCAL_CACHE_VOLUME_USAGE)
      --allowed-local-cache-volume-usage-margin=5
            During cleanup of local cache werf would delete local cache data until volume usage     
            becomes below "allowed-local-cache-volume-usage -                                       
            allowed-local-cache-volume-usage-margin" level (default 5% or                           
            $WERF_ALLOWED_LOCAL_CACHE_VOLUME_USAGE_MARGIN)
      --backend-network=""
            Network mode for the build containers ($WERF_BACKEND_NETWORK or nothing by default)
      --backend-storage-path=""
            Use specified path to the local backend (Docker or Buildah) storage to check backend    
            storage volume usage while performing garbage collection of local backend images        
            (detect local backend storage path by default or use $WERF_BACKEND_STORAGE_PATH)
      --bake-service-values=false
            Also merge the service values (images, repo, env, commit) into values.yaml of the       
            published chart, for Helm, Argo CD, Flux and other tools that don`t read .werf-data,    
            also when the chart is a dependency of another chart ($WERF_BAKE_SERVICE_VALUES or      
            false by default)
      --build-report-operations=true
            Collect low-level operations statistics for the whole command run: add Operations,      
            StageCache and RegistryCache sections to the build report and print operations summary  
            before the command exits (by default $WERF_BUILD_REPORT_OPERATIONS or true). Also       
            enabled by --log-debug
      --build-report-path=""
            Change build report path and format (by default $WERF_BUILD_REPORT_PATH or              
            ".werf-build-report.json" if not set). Extension must be either .json for JSON format   
            or .env for env-file format. If extension not specified, then .json is used
      --cache-repo=[]
            Specify one or multiple cache repos with images that will be used as a cache. Cache     
            will be populated when pushing newly built images into the primary repo and when        
            pulling existing images from the primary repo. Cache repo will be used to pull images   
            and to get manifests before making requests to the primary repo.
            Also, can be specified with $WERF_CACHE_REPO or $WERF_CACHE_REPO_* (e.g.                
            $WERF_CACHE_REPO_1=..., $WERF_CACHE_REPO_2=...)
      --compression-format=""
            Compress image layers pushed to the container registry with the specified format: gzip, 
            zstd or none for uncompressed layers ($WERF_COMPRESSION_FORMAT or gzip by default).     
            Images with zstd or none layers are published with the OCI manifest format. The         
            compression settings in werf.yaml take precedence. Docker requires the containerd image 
            store for zstd and none
      --compression-level=""
            Compress image layers pushed to the container registry with the specified level: 0-9    
            for gzip, 1-22 for zstd ($WERF_COMPRESSION_LEVEL or the default level of the            
            compression format by default). The level applies only to layers not yet published in   
            this format. The compression settings in werf.yaml take precedence. Docker requires the 
            containerd image store. Docker cannot set a gzip level for Stapel stages built with     
            docker commit
      --config=""
            Use custom configuration file (default $WERF_CONFIG or werf.yaml in the project         
            directory)
      --config-render-path=""
            Custom path for storing rendered configuration file
      --config-templates-dir=""
            Custom configuration templates directory (default $WERF_CONFIG_TEMPLATES_DIR or .werf   
            in working directory)
      --container-registry-mirror=[]
            (Buildah-only) Use specified mirrors for docker.io ($WERF_CONTAINER_REGISTRY_MIRROR or  
            $WERF_CONTAINER_REGISTRY_MIRROR_*)
      --debug-templates=false
            Enable debug mode for Go templates (default $WERF_DEBUG_TEMPLATES or false)
      --dev=false
            Enable development mode (default $WERF_DEV).
            The mode allows working with project files without doing redundant commits during       
            debugging and development
      --dev-branch="_werf-dev"
            Set dev git branch name (default $WERF_DEV_BRANCH or "_werf-dev")
      --dev-ignore=[]
            Add rules to ignore tracked and untracked changes in development mode (can specify      
            multiple).
            Also, can be specified with $WERF_DEV_IGNORE or $WERF_DEV_IGNORE_* (e.g.                
            $WERF_DEV_IGNORE_TESTS=*_test.go, $WERF_DEV_IGNORE_DOCS=path/to/docs)
      --dir=""
            Use specified project directory where project’s werf.yaml and other configuration files 
            should reside (default $WERF_DIR or current working directory)
      --disable-auto-host-cleanup=false
            Disable auto host cleanup procedure in main werf commands like werf-build,              
            werf-converge and other (default disabled or WERF_DISABLE_AUTO_HOST_CLEANUP)
      --disable-default-secret-values=false
            Do not use secret values from the default .helm/secret-values.yaml file (default        
            $WERF_DISABLE_DEFAULT_SECRET_VALUES or false)
      --disable-default-values=false
            Do not use values from the default .helm/values.yaml file (default                      
            $WERF_DISABLE_DEFAULT_VALUES or false)
      --docker-config=""
            Specify docker config directory path. Default $WERF_DOCKER_CONFIG or $DOCKER_CONFIG or  
            ~/.docker (in the order of priority)
            Command needs granted permissions to read, pull and push images into the specified repo 
            and to pull base images
      --env=""
            Use specified environment (default $WERF_ENV)
      --final-images-only=true
            Process final images only ($WERF_FINAL_IMAGES_ONLY or true by default)
      --final-repo=""
            Container registry storage address (default $WERF_FINAL_REPO)
      --final-repo-container-registry=""
            Choose final-repo container registry implementation.
            The following container registries are supported: ecr, acr, default, dockerhub, gcr,    
            github, gitlab, harbor, quay.
            Default $WERF_FINAL_REPO_CONTAINER_REGISTRY or auto mode (detect container registry by  
            repo address).
      --git-work-tree=""
            Use specified git work tree dir (default $WERF_WORK_TREE or lookup for directory that   
            contains .git in the current or parent directories)
      --giterminism-config=""
            Custom path to the giterminism configuration file relative to working directory         
            (default $WERF_GITERMINISM_CONFIG or werf-giterminism.yaml in working directory)
      --home-dir=""
            Use specified dir to store werf cache files and dirs (default $WERF_HOME or ~/.werf)
      --insecure-helm-dependencies=false
            Allow insecure oci registries to be used in the Chart.yaml dependencies configuration   
            (default $WERF_INSECURE_HELM_DEPENDENCIES)
      --insecure-registry=false
            Use plain HTTP requests when accessing a registry (default $WERF_INSECURE_REGISTRY)
      --introspect-before-error=false
            Introspect failed stage in the clean state, before running all assembly instructions of 
            the stage
      --introspect-error=false
            Introspect failed stage in the state, right after running failed assembly instruction
      --introspect-stage=[]
            Introspect a specific stage. The option can be used multiple times to introspect        
            several stages.
            
            There are the following formats to use:
            * specify IMAGE_NAME/STAGE_NAME to introspect stage STAGE_NAME of image IMAGE_NAME
            * specify STAGE_NAME or */STAGE_NAME for the introspection of all existing stages with  
            name STAGE_NAME
            
            IMAGE_NAME is the name of an image described in werf.yaml.
            STAGE_NAME should be one of the following: from, beforeInstall,                         
            dependenciesBeforeInstall, gitArchive, install, dependenciesAfterInstall, beforeSetup,  
            dependenciesBeforeSetup, setup, dependenciesAfterSetup, gitCache, gitLatestPatch,       
            dockerfile, imageSpec
      --kube-config=""
            Kubernetes config file path (default $WERF_KUBE_CONFIG, or $WERF_KUBECONFIG, or         
            $KUBECONFIG)
      --kube-config-base64=""
            Kubernetes config data as base64 string (default $WERF_KUBE_CONFIG_BASE64 or            
            $WERF_KUBECONFIG_BASE64 or $KUBECONFIG_BASE64)
      --kube-context=""
            Kubernetes config context (default $WERF_KUBE_CONTEXT)
      --log-color-mode="auto"
            Set log color mode.
            Supported on, off and auto (based on the stdout’s file descriptor referring to a        
            terminal) modes.
            Default $WERF_LOG_COLOR_MODE or auto mode.
      --log-debug=false
            Enable debug (default $WERF_LOG_DEBUG).
      --log-pretty=true
            Enable emojis, auto line wrapping and log process border (default $WERF_LOG_PRETTY or   
            true).
      --log-project-dir=false
            Print current project directory path (default $WERF_LOG_PROJECT_DIR)
      --log-quiet=false
            Disable explanatory output (default $WERF_LOG_QUIET).
      --log-terminal-width=-1
            Set log terminal width.
            Defaults to:
            * $WERF_LOG_TERMINAL_WIDTH
            * interactive terminal width or 140
      --log-time=false
            Add time to log entries for precise event time tracking (default $WERF_LOG_TIME or      
            false).
      --log-time-format="2006-01-02T15:04:05Z07:00"
            Specify custom log time format (default $WERF_LOG_TIME_FORMAT or RFC3339 format).
      --log-verbose=false
            Enable verbose output (default $WERF_LOG_VERBOSE).
      --loose-giterminism=false
            Loose werf giterminism mode restrictions
      --meta-repo=""
            Container registry storage address (default $WERF_META_REPO)
      --no-default-patches=false
            Ignore patches.yaml of the top-level chart and subcharts (default                       
            $WERF_NO_DEFAULT_PATCHES or false)
  -p, --parallel=true
            Run in parallel (default $WERF_PARALLEL or true)
      --parallel-tasks-limit=5
            Parallel tasks limit, set -1 to remove the limitation (default                          
            $WERF_PARALLEL_TASKS_LIMIT or 5)
      --patches=[]
            Additional patches files (render patches for rendered resources, diff patches for drift 
            detection). Also, can be defined with $WERF_PATCHES or $WERF_PATCHES_* (e.g.            
            $WERF_PATCHES_1=.helm/patches_1.yaml, $WERF_PATCHES_2=.helm/patches_2.yaml)
      --platform=[]
            Enable platform emulation when building images with werf, format: OS/ARCH[/VARIANT]     
            ($WERF_PLATFORM or $DOCKER_DEFAULT_PLATFORM by default)
      --repo=""
            Container registry storage address (default $WERF_REPO)
      --repo-container-registry=""
            Choose repo container registry implementation.
            The following container registries are supported: ecr, acr, default, dockerhub, gcr,    
            github, gitlab, harbor, quay.
            Default $WERF_REPO_CONTAINER_REGISTRY or auto mode (detect container registry by repo   
            address).
  -Z, --require-built-images=false
            Requires all used images to be previously built and exist in repo. Exits with error if  
            needed images are not cached and so require to run build instructions (default          
            $WERF_REQUIRE_BUILT_IMAGES)
      --save-build-report=false
            Save build report (by default $WERF_SAVE_BUILD_REPORT or false). Its path and format    
            configured with --build-report-path
      --secondary-repo=[]
            Specify one or multiple secondary read-only repos with images that will be used as a    
            cache.
            Also, can be specified with $WERF_SECONDARY_REPO or $WERF_SECONDARY_REPO_* (e.g.        
            $WERF_SECONDARY_REPO_1=..., $WERF_SECONDARY_REPO_2=...)
      --secret-values=[]
            Specify helm secret values in a YAML file (can specify multiple). Also, can be defined  
            with $WERF_SECRET_VALUES or $WERF_SECRET_VALUES_* (e.g.                                 
            $WERF_SECRET_VALUES_ENV=.helm/secret_values_test.yaml,                                  
            $WERF_SECRET_VALUES_DB=.helm/secret_values_db.yaml)
      --set=[]
            Set helm values on the command line (can specify multiple or separate values with       
            commas: key1=val1,key2=val2).
            Also, can be defined with $WERF_SET or $WERF_SET_* (e.g. $WERF_SET_1=key1=val1,         
            $WERF_SET_2=key2=val2)
      --set-file=[]
            Set values from respective files specified via the command line (can specify multiple   
            or separate values with commas: key1=path1,key2=path2).
            Also, can be defined with $WERF_SET_FILE or $WERF_SET_FILE_* (e.g.                      
            $WERF_SET_FILE_1=key1=path1, $WERF_SET_FILE_2=key2=val2)
      --set-json=[]
            Set new values, where the key is the value path and the value is JSON (can specify      
            multiple or separate values with commas: key1=val1,key2=val2).
            Also, can be defined with $WERF_SET_JSON or $WERF_SET_JSON_* (e.g.                      
            $WERF_SET_JSON_1=key1=val1, $WERF_SET_JSON_2=key2=val2)
      --set-literal=[]
            Set new values, where the key is the value path and the value is the value. The value   
            will always become a literal string (can specify multiple or separate values with       
            commas: key1=val1,key2=val2).)
            Also, can be defined with $WERF_SET_LITERAL or $WERF_SET_LITERAL_* (e.g.                
            $WERF_SET_LITERAL_1=key1=val1, $WERF_SET_LITERAL_2=key2=val2)
      --set-root-json=[]
            Set new keys in arbitrary things in the global root context ("$"), where the key is the 
            value path and the value is JSON. This is meant to be generated inside the program, so  
            use --set-json instead, unless you REALLY know what you are doing. Can specify multiple 
            or separate values with commas: key1=val1,key2=val2.
            Also, can be defined with $WERF_SET_ROOT_JSON or $WERF_SET_ROOT_JSON_* (e.g.            
            $WERF_SET_ROOT_JSON_1=key1=val1, $WERF_SET_ROOT_JSON_2=key2=val2)
      --set-string=[]
            Set STRING helm values on the command line (can specify multiple or separate values     
            with commas: key1=val1,key2=val2).
            Also, can be defined with $WERF_SET_STRING or $WERF_SET_STRING_* (e.g.                  
            $WERF_SET_STRING_1=key1=val1, $WERF_SET_STRING_2=key2=val2)
  -L, --skip-dependencies-repo-refresh=false
            Do not refresh helm chart repositories locally cached index
      --skip-tls-verify-helm-dependencies=false
            Skip TLS certificate validation when accessing a Helm charts repository (default        
            $WERF_SKIP_TLS_VERIFY_HELM_DEPENDENCIES)
      --skip-tls-verify-registry=false
            Skip TLS certificate validation when accessing a registry (default                      
            $WERF_SKIP_TLS_VERIFY_REGISTRY)
      --ssh-key=[]
            Use only specific ssh key(s).
            Can be specified with $WERF_SSH_KEY or $WERF_SSH_KEY_* (e.g.                            
            $WERF_SSH_KEY_REPO=~/.ssh/repo_rsa, $WERF_SSH_KEY_NODEJS=~/.ssh/nodejs_rsa).
            Defaults to $WERF_SSH_KEY or $WERF_SSH_KEY_*, system ssh-agent or ~/.ssh/{id_rsa|id_dsa}
  -S, --synchronization=""
            Address of synchronizer for multiple werf processes to work with a single repo.
            
            Default:
             - $WERF_SYNCHRONIZATION, or
             - :local if --repo is not specified, or
             - https://synchronization.werf.io if --repo has been specified.
            
            The same address should be specified for all werf processes that work with a single     
            repo. :local address allows execution of werf processes from a single host only
      --tag="latest"
            Publish bundle into container registry repo by the provided tag and by the chart        
            version: the tag itself if it is strict semver (a leading `v` is dropped), otherwise    
            `0.0.0-<unix time>-<tag slug>`, where the slug is the lowercased tag with each run of   
            characters other than letters and digits replaced by `-`, cut and suffixed with `-<8    
            hex digits of the tag SHA-256>` if the version would be longer than 128 characters. A   
            `+` in the pushed tags is replaced by `_` ($WERF_TAG or latest by default)
      --tmp-dir=""
            Use specified dir to store tmp files and dirs (default $WERF_TMP_DIR or system tmp dir)
      --use-build-report=false
            Use build report, previously saved with --save-build-report (by default                 
            $WERF_USE_BUILD_REPORT or false). Its path and format configured with                   
            --build-report-path
      --use-custom-tag=""
            Use a tag alias in helm templates instead of an image content-based tag (NOT            
            RECOMMENDED).
            The alias may contain the following shortcuts:
            - %image%, %image_slug% or %image_safe_slug% to use the image name (necessary if there  
            is more than one image in the werf config);
            - %image_content_based_tag% to use a content-based tag.
            For cleaning custom tags and associated content-based tag are treated as one.
            Also, can be defined with $WERF_USE_CUSTOM_TAG (e.g. $WERF_USE_CUSTOM_TAG="%image%-tag")
      --values=[]
            Specify helm values in a YAML file or a URL (can specify multiple). Also, can be        
            defined with $WERF_VALUES or $WERF_VALUES_* (e.g. $WERF_VALUES_1=.helm/values_1.yaml,   
            $WERF_VALUES_2=.helm/values_2.yaml)
      --without-images=false
            Disable building of images defined in the werf.yaml (if any) and usage of such images   
            in the .helm/templates ($WERF_WITHOUT_IMAGES or false by default — e.g. enable all      
            images defined in the werf.yaml by default)
```

