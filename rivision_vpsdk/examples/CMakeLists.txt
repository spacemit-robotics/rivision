#[[
    the examples of the sdk.

    they are built only when VPSDK_BUILD_EXAMPLES is ON.

    the three first examples are the three ways to feed the sdk:

      example_single_camera   one camera, the simplest case
      example_multi_camera    several cameras that share ONE model: the
                              frames are merged into a batch and the npu
                              runs them together
      example_push_source     the pictures come from the application (a
                              push source), not from a camera

    the four last examples are the FEATURES of the sdk that a deployment
    needs, one example per feature:

      example_multi_model     several models that compete for the cores of
                              the npu, with the limit of the cores and the
                              priority of the models
      example_multi_model_app the TEMPLATE of a multi model application:
                              one stream that feeds several models, the
                              routing of the results, the triggers
      example_camera_priority the cameras do not have the same importance:
                              the critical camera is served first
      example_trigger         reacting to the events instead of to the
                              stream: the alarms, the debounce
      example_orchestration   several pipelines that work together: the
                              life cycle, the shared state, the resources
      example_cascade         the two stage inference: a secondary model
                              that eats the boxes of a primary one
      example_on_demand       an episodic model: it runs only when the
                              application asks for it, and it borrows the
                              cores of the npu exclusively
      example_raw_stream      the RAW stream: the picture of the camera is
                              published without any drawing, and the
                              detections are delivered to the application
      example_sinks           SEVERAL outputs of the same results: a json
                              file, a text log and a kafka topic, with the
                              bounded queue that keeps the network out of
                              the thread of the detection
]]
set(VPSDK_EXAMPLES
    example_single_camera
    example_multi_camera
    example_push_source
    example_multi_model
    example_multi_model_app
    example_camera_priority
    example_trigger
    example_orchestration
    example_cascade
    example_on_demand
    example_raw_stream
    example_track_id
    example_multimodal
    example_embedding
    example_sinks)

foreach(example ${VPSDK_EXAMPLES})
    add_executable(${example} ${example}.cpp)
    target_link_libraries(${example} PRIVATE vpsdk)
    set_target_properties(${example} PROPERTIES
        RUNTIME_OUTPUT_DIRECTORY ${CMAKE_BINARY_DIR}/bin)
endforeach()
